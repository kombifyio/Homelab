// Package meenrollment gives a homelab on the person's own server its own
// kombify.me address and tunnel, enrolled at kombify Me under that person's
// kombify account.
//
// Homelab holds the enrollment key only as a derivation: the same homelab and
// Ref always yield the same key, and nothing secret is stored. The Ref itself
// follows from the homelab, so a repeat after a lost answer, a reload or a
// restart signs with the same key and kombify Me answers the same enrollment. The person's
// signed-in client confirms the enrollment at kombify Me with a proof this
// package prints (Request). The pinned StackKits CLI then allocates the
// address (Enroll) and gives it up again (Release).
package meenrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ConfigKey is where a stack's user configuration keeps its Enrollment.
const ConfigKey = "me_enrollment"

// KeptConfigKey is where the record of a removed homelab keeps the Enrollment
// of a home that goes on without this installation. It stands beside the user
// configuration, which is wiped with the removal: without it nobody here could
// give the address up when the person's data is erased. It holds the ID and the
// Ref, which is all Release needs, and neither the e-mail address nor the name.
const KeptConfigKey = "kept_me_enrollment"

const (
	keyLabel       = "homelab.kombify-me.enrollment-key/v1"
	refLabel       = "homelab.kombify-me.enrollment-ref/v1"
	commandTimeout = 45 * time.Second
	maxCLIError    = 600
)

// The files the StackKits CLI keeps its kombify Me custody in, below its
// workspace.
var (
	keyFile          = filepath.Join(".stackkit", "custody", "kombify-me", "account-enrollment-ed25519.key")
	registrationFile = filepath.Join(".stackkit", "custody", "kombify-me", "registration.json")
)

var (
	enrollmentID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	keyRef       = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	baseLabel    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Homelab names the stack an enrollment belongs to.
type Homelab struct{ TenantID, OwnerID, StackID string }

// Proof is what the person's client posts unchanged to
// /v1/subdomains/auth/register of the kombify API. It holds no secret.
type Proof struct {
	Email     string `json:"email"`
	PublicKey string `json:"public_key"`
	Nonce     string `json:"nonce"`
	Signature string `json:"signature"`
}

// Enrollment is one confirmed enrollment. It holds no secret: Ref selects the
// key only together with this installation's own secret.
type Enrollment struct {
	ID    string `json:"id"`
	Ref   string `json:"ref"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// Valid reports whether the enrollment can be used.
func (e Enrollment) Valid() bool {
	return e.Releasable() && strings.Contains(e.Email, "@")
}

// Releasable reports whether the enrollment can be given up.
func (e Enrollment) Releasable() bool { return enrollmentID.MatchString(e.ID) && ValidRef(e.Ref) }

// KeptMap is the form the record of a removed homelab keeps.
func (e Enrollment) KeptMap() map[string]any { return map[string]any{"id": e.ID, "ref": e.Ref} }

// ValidRef reports whether ref has the form Request answers.
func ValidRef(ref string) bool { return keyRef.MatchString(ref) }

// Map is the form a stack's configuration keeps.
func (e Enrollment) Map() map[string]any {
	return map[string]any{"id": e.ID, "ref": e.Ref, "email": e.Email, "name": e.Name}
}

// FromStackConfig reads the enrollment of a stored stack configuration.
func FromStackConfig(config map[string]any) (Enrollment, bool) {
	user, _ := config["user_config"].(map[string]any)
	enrollment := parse(user[ConfigKey])
	if !enrollment.Valid() {
		return Enrollment{}, false
	}
	return enrollment, true
}

// KeptFromStackConfig reads the enrollment a removed homelab left to its home:
// enough to give it up, and nothing else.
func KeptFromStackConfig(config map[string]any) (Enrollment, bool) {
	enrollment := parse(config[KeptConfigKey])
	return Enrollment{ID: enrollment.ID, Ref: enrollment.Ref}, enrollment.Releasable()
}

func parse(value any) (enrollment Enrollment) {
	raw, err := json.Marshal(value)
	if err != nil || json.Unmarshal(raw, &enrollment) != nil {
		return Enrollment{}
	}
	return enrollment
}

// Service runs the pinned StackKits CLI for enrollments.
type Service struct {
	secret []byte
	binary string
}

// New returns nil without a secret or a CLI: this installation then gives no
// kombify.me addresses to a person's own server.
func New(secret []byte, binary string) *Service {
	if len(secret) == 0 || strings.TrimSpace(binary) == "" {
		return nil
	}
	return &Service{secret: bytes.Clone(secret), binary: binary}
}

// Request prints a fresh proof for homelab and the Ref of the key it is
// signed with. usedRef names the Ref kombify Me refused because its enrollment
// was given up: that key never enrolls again, so the Ref after it is taken.
func (s *Service) Request(ctx context.Context, homelab Homelab, email, usedRef string) (Proof, string, error) {
	seed, err := s.derive(refLabel, homelab, usedRef, 16)
	if err != nil {
		return Proof{}, "", err
	}
	ref := base64.RawURLEncoding.EncodeToString(seed)
	var proof Proof
	err = s.workspace(homelab, ref, func(dir string) error {
		output, err := s.run(ctx, dir, "reach", "registration", "request", "--email", email)
		if err != nil {
			return err
		}
		var result struct {
			Data Proof `json:"data"`
		}
		if json.Unmarshal(output, &result) != nil || result.Data.PublicKey == "" || result.Data.Nonce == "" || result.Data.Signature == "" {
			return errors.New("the StackKits CLI printed no enrollment proof")
		}
		proof = result.Data
		return nil
	})
	return proof, ref, err
}

// Enroll finishes a confirmed enrollment and returns its address label and the
// registration for the home. The registration is a secret. A repeat keeps the
// address and replaces the registration's key.
func (s *Service) Enroll(ctx context.Context, homelab Homelab, enrollment Enrollment) (base string, registration []byte, err error) {
	if !enrollment.Valid() {
		return "", nil, errors.New("the kombify Me enrollment is incomplete")
	}
	err = s.workspace(homelab, enrollment.Ref, func(dir string) error {
		if _, err := s.run(ctx, dir, "reach", "registration", "enroll", "--enrollment-id", enrollment.ID,
			"--email", enrollment.Email, "--name", enrollment.Name, "--non-interactive", "--json"); err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(dir, registrationFile)) // #nosec G304 -- a fixed name in this call's own scratch directory.
		if err != nil {
			return fmt.Errorf("read the kombify Me registration: %w", err)
		}
		var stored struct {
			Base string `json:"base"`
		}
		if json.Unmarshal(raw, &stored) != nil || !baseLabel.MatchString(stored.Base) {
			return errors.New("the StackKits CLI stored no kombify.me address")
		}
		base, registration = stored.Base, raw
		return nil
	})
	return base, registration, err
}

// Release gives the enrollment and its address up at kombify Me. An
// enrollment that is already gone is released.
func (s *Service) Release(ctx context.Context, homelab Homelab, enrollment Enrollment) error {
	if !enrollment.Releasable() {
		return errors.New("the kombify Me enrollment is incomplete")
	}
	return s.workspace(homelab, enrollment.Ref, func(dir string) error {
		_, err := s.run(ctx, dir, "reach", "registration", "remove", "--enrollment-id", enrollment.ID)
		return err
	})
}

// workspace runs use in a scratch StackKits workspace that holds the derived
// enrollment key, and removes it afterwards.
func (s *Service) workspace(homelab Homelab, ref string, use func(dir string) error) error {
	key, err := s.key(homelab, ref)
	if err != nil {
		return err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return errors.New("cannot encode the enrollment key")
	}
	dir, err := os.MkdirTemp("", "me-enrollment-")
	if err != nil {
		return fmt.Errorf("create the enrollment workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, keyFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create the enrollment workspace: %w", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), 0o600); err != nil {
		return fmt.Errorf("create the enrollment workspace: %w", err)
	}
	return use(dir)
}

func (s *Service) key(homelab Homelab, ref string) (ed25519.PrivateKey, error) {
	if !keyRef.MatchString(ref) {
		return nil, errors.New("a kombify Me enrollment key needs its reference")
	}
	seed, err := s.derive(keyLabel, homelab, ref, ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func (s *Service) derive(label string, homelab Homelab, ref string, size int) ([]byte, error) {
	if s == nil {
		return nil, errors.New("kombify Me enrollment is not configured")
	}
	if homelab.TenantID == "" || homelab.OwnerID == "" || homelab.StackID == "" {
		return nil, errors.New("a kombify Me enrollment needs a tenant, an owner and a stack")
	}
	info := label
	for _, field := range []string{homelab.TenantID, homelab.OwnerID, homelab.StackID, ref} {
		info += fmt.Sprintf("|%d:%s", len(field), field)
	}
	seed, err := hkdf.Key(sha256.New, s.secret, nil, info, size)
	if err != nil {
		return nil, errors.New("cannot derive the kombify Me enrollment")
	}
	return seed, nil
}

// CommandError is a refusal of the StackKits CLI. Message is its own text,
// which names what the person can do; it holds no secret.
type CommandError struct{ Message string }

func (e *CommandError) Error() string { return "StackKits CLI: " + e.Message }

func (s *Service) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.binary, append([]string{"--no-log", "--chdir", dir}, args...)...) // #nosec G204 -- the binary is release-admitted and every argument is validated or a fixed word.
	cmd.Dir = dir
	// The CLI gets none of the service's secrets.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "LANG=C.UTF-8"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("the kombify Me enrollment took too long: %w", ctx.Err())
		}
		message := strings.TrimSpace(stderr.String())
		if len(message) > maxCLIError {
			message = strings.ToValidUTF8(message[:maxCLIError], "")
		}
		if message == "" {
			message = err.Error()
		}
		return nil, &CommandError{Message: message}
	}
	return stdout.Bytes(), nil
}
