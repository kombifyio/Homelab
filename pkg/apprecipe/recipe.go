// Package apprecipe turns "I want app X" into a correct own-application
// document without inventing one.
//
// A recipe holds everything needed to set up one application: the upstream
// project, the homelab.own-application document StackKits runs, the credentials
// it needs (their names and how each is made, never a value), what the person
// has to answer, and what the installed application is called and links to.
//
// Draft builds a recipe from facts that already exist: the service templates
// the application catalog is generated from, or a Docker Compose text a person
// or an agent hands in. A part the document cannot carry is a Finding, never a
// silent omission.
//
// # Side effects
//
// None. Nothing here opens a file, a socket or a process: a Compose text is
// data, and the images and addresses it names are never contacted.
package apprecipe

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// APIVersion names the recipe contract.
const APIVersion = "homelab.app-recipe/v1"

const (
	// HostnamePlaceholder stands in a document for the address the application
	// gets, {{homelab:hostname:<suffix>}} for a further one. The addresses are
	// the person's, so no recipe holds them: Homelab puts them in when it admits
	// the document for one server (CompleteAddresses, FillHostnames).
	HostnamePlaceholder = markerPrefix + "hostname}}"
	// secretMarker opens the place of one secret value in a slot template.
	secretMarker = markerPrefix + "secret:"
	markerPrefix = "{{homelab:"
	markerSuffix = "}}"
)

// maxRecipeBytes bounds one stored or returned recipe.
const maxRecipeBytes = 128 << 10

// Recipe is one homelab.app-recipe/v1 document.
type Recipe struct {
	APIVersion  string   `json:"api_version"`
	Key         string   `json:"key"`
	DisplayName string   `json:"display_name"`
	Category    string   `json:"category,omitempty"`
	Project     Project  `json:"project"`
	Sources     []Source `json:"sources"`
	// Document is the homelab.own-application document without its hostname. It
	// is absent while no admitted document can carry the application.
	Document json.RawMessage `json:"document,omitempty"`
	// SecretValues are the values to make or to ask for; Secrets are the
	// variables of the document that take them.
	SecretValues  []SecretValue `json:"secret_values"`
	Secrets       []Secret      `json:"secrets"`
	Questions     []Question    `json:"questions"`
	Profile       Profile       `json:"profile"`
	MinimumMemory Memory        `json:"minimum_memory"`
	Evidence      Evidence      `json:"evidence"`
}

// LicenseUnknown is the license of a project nobody has determined yet.
const LicenseUnknown = "unknown"

// Project is the upstream project of the application.
type Project struct {
	Homepage   string `json:"homepage,omitempty"`
	SourceRepo string `json:"source_repo,omitempty"`
	// License is an SPDX identifier or LicenseUnknown.
	License string `json:"license"`
}

// Source says where the facts of a recipe come from. ID is the upstream
// template collection, or SourceCompose for a Compose text that was handed in.
type Source struct {
	ID      string `json:"id"`
	URL     string `json:"url,omitempty"`
	License string `json:"license,omitempty"`
}

// SourceCompose marks facts read from a Compose text the caller supplied.
const SourceCompose = "compose"

// How a secret value comes to be.
const (
	SecretGenerated = "generated"
	SecretProvided  = "provided"
)

// Formats of a generated value. Length counts characters, for base64 the
// random bytes that are encoded.
const (
	FormatAlphanumeric = "alphanumeric"
	FormatHex          = "hex"
	FormatBase64       = "base64"
	FormatUUID         = "uuid"
)

// SecretValue is one credential of the application: random, or asked for.
type SecretValue struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Format string `json:"format,omitempty"`
	Length int    `json:"length,omitempty"`
	// SignIn marks a value a person needs to sign in to the application itself.
	SignIn bool `json:"sign_in,omitempty"`
}

// Secret is one variable of the document that holds a credential. Slot is the
// key of the private secrets file; Template is its value with
// {{homelab:secret:<name>}} for every secret value in it, so a database
// address and the database itself get the same password.
type Secret struct {
	Service  string `json:"service,omitempty"`
	Key      string `json:"key"`
	Slot     string `json:"slot"`
	Kind     string `json:"kind"`
	Template string `json:"template"`
}

// Kinds of questions.
const (
	QuestionChoice  = "choice"
	QuestionSetting = "setting"
	QuestionSecret  = "secret"
)

// Question is something the facts do not say. An unanswered question that is
// not required keeps Default. The answer goes back under ID; an answer to a
// secret question never does: it reaches the server sealed, as a secret value.
type Question struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Service  string   `json:"service,omitempty"`
	Key      string   `json:"key,omitempty"`
	Required bool     `json:"required"`
	Default  string   `json:"default,omitempty"`
	Options  []string `json:"options,omitempty"`
	// Reason is the code of why Default is proposed, ReasonKeys the settings it
	// rests on: a page says both in the person's language, Text in English.
	Reason     string   `json:"reason,omitempty"`
	ReasonKeys []string `json:"reason_keys,omitempty"`
	Text       string   `json:"text"`
}

// Profile is what an installed application is called and links to.
type Profile struct {
	DisplayName string        `json:"display_name"`
	Summary     string        `json:"summary"`
	Icon        string        `json:"icon"`
	Links       []ProfileLink `json:"links"`
}

// ProfileLink is one link of a profile. Platform belongs to a client only.
type ProfileLink struct {
	Kind     string `json:"kind"`
	Platform string `json:"platform,omitempty"`
	Label    string `json:"label"`
	URL      string `json:"url"`
}

var (
	profileLinkKinds     = []string{"guide", "client", "source", "support"}
	profileLinkPlatforms = []string{"web", "ios", "android", "windows", "macos", "linux"}
)

// Where a memory figure comes from: the limits the source itself states, or
// the default limits of the own-application contract because it states none.
const (
	MemoryFromSource  = "source"
	MemoryFromDefault = "default"
)

// Memory is what the application may use together over all its containers.
type Memory struct {
	MiB   int    `json:"mib"`
	Basis string `json:"basis"`
}

// Evidence states.
const (
	// EvidenceDraft: built from facts, never run.
	EvidenceDraft = "draft"
	// EvidenceReviewed: StackKits admitted it and resolved its images.
	EvidenceReviewed = "reviewed"
	// EvidenceProven: created on a real server and answering there.
	EvidenceProven = "proven"
)

// Evidence says how far a recipe was shown to work.
type Evidence struct {
	State            string `json:"state"`
	StackKitsVersion string `json:"stackkits_version,omitempty"`
	// Date is the day of a reviewed or proven state, YYYY-MM-DD.
	Date string `json:"date,omitempty"`
}

var (
	keyPattern       = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	secretUsePattern = regexp.MustCompile(regexp.QuoteMeta(secretMarker) + `([a-z0-9-]+)` + regexp.QuoteMeta(markerSuffix))
	spdxPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+-]{0,63}$`)
)

const maxKeyLength = 64

// ValidKey reports whether key can name a recipe.
func ValidKey(key string) bool { return len(key) <= maxKeyLength && keyPattern.MatchString(key) }

// Validate admits a recipe: a document StackKits' contract accepts that names
// no address and no credential, and secrets, links and evidence that hold
// together. It is the gate before a recipe is returned or stored.
func (r Recipe) Validate() error {
	if r.APIVersion != APIVersion {
		return fmt.Errorf("unsupported app recipe api_version %q", r.APIVersion)
	}
	if !ValidKey(r.Key) || strings.TrimSpace(r.DisplayName) == "" || len(r.DisplayName) > 120 {
		return errors.New("a recipe needs a key and a display name")
	}
	if r.Project.License == "" || !spdxPattern.MatchString(r.Project.License) {
		return errors.New("the project license is an SPDX identifier or unknown")
	}
	if err := r.Profile.validate(); err != nil {
		return err
	}
	if err := r.Evidence.validate(); err != nil {
		return err
	}
	if len(r.Document) == 0 {
		if r.Evidence.State != EvidenceDraft {
			return errors.New("only a draft may lack its document")
		}
		return nil
	}
	application, err := r.Application()
	if err != nil {
		return err
	}
	if err := r.validateSecrets(application); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil || len(raw) > maxRecipeBytes {
		return errors.New("the recipe exceeds its bound")
	}
	return nil
}

// Application parses the recipe's document by the contract StackKits publishes.
func (r Recipe) Application() (contract.Application, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(r.Document, &fields) != nil {
		return contract.Application{}, errors.New("the recipe document is not a JSON object")
	}
	if _, named := fields["hostname"]; named {
		return contract.Application{}, errors.New("a recipe document never names an address")
	}
	return admit(fields)
}

// admit parses a document without its hostname: example addresses stand in for
// those a person's homelab gives the application.
func admit(fields map[string]json.RawMessage) (contract.Application, error) {
	var name string
	_ = json.Unmarshal(fields["name"], &name)
	if fields == nil {
		return contract.Application{}, errors.New("the recipe document is not a JSON object")
	}
	filled := maps.Clone(fields)
	CompleteAddresses(filled, name, "example.com")
	raw, err := json.Marshal(filled)
	if err != nil {
		return contract.Application{}, err
	}
	raw = FillHostnames(raw, "own-"+name+".example.com")
	if HasPlaceholder(string(raw)) {
		return contract.Application{}, errors.New("the document holds a placeholder nothing fills in")
	}
	application, err := contract.Parse(raw)
	if err != nil {
		return application, err
	}
	if names := stackkitcommand.OwnApplicationCredentialNames(application); len(names) != 0 {
		return application, errors.New("the document holds a credential in " + strings.Join(names, ", "))
	}
	return application, nil
}

func (r Recipe) validateSecrets(application contract.Application) error {
	values := map[string]SecretValue{}
	for _, value := range r.SecretValues {
		if value.Name != secretName(value.Name) || values[value.Name].Name != "" {
			return errors.New("secret values need unique lowercase names")
		}
		if err := value.validate(); err != nil {
			return err
		}
		values[value.Name] = value
	}
	made := map[string]contract.GeneratedSecret{}
	for _, secret := range application.GeneratedSecrets {
		made[secret.Name] = secret
	}
	slots, texts := application.SecretSlots(), application.GeneratedSlots()
	if len(slots) != len(r.Secrets) {
		return errors.New("the recipe describes every secret variable of its document and no other")
	}
	for _, secret := range r.Secrets {
		slot := secret.Key
		if secret.Service != "" {
			slot = contract.SecretSlotKey(secret.Service, secret.Key)
		}
		if _, declared := slots[slot]; !declared || secret.Slot != slot {
			return fmt.Errorf("secret %s is no secret variable of the document", secret.Slot)
		}
		delete(slots, slot)
		used := secretUsePattern.FindAllStringSubmatch(secret.Template, -1)
		if len(used) == 0 {
			return fmt.Errorf("secret %s takes no secret value", slot)
		}
		kind := kindOf(secret.Template, r.SecretValues)
		for _, use := range used {
			value, ok := values[use[1]]
			if !ok || value.Kind != kind {
				return fmt.Errorf("secret %s takes the unknown value %s", slot, use[1])
			}
			// The document itself says how the server makes the value.
			if kind == SecretGenerated && made[value.Name] != value.generated() {
				return fmt.Errorf("the document makes %s in another way", value.Name)
			}
		}
		if text := texts[slot]; kind == SecretGenerated && text != generatedText(secret.Template) || kind == SecretProvided && text != "" {
			return fmt.Errorf("the document fills secret %s in another way", slot)
		}
		if secret.Kind != kind {
			return fmt.Errorf("secret %s states the wrong kind", slot)
		}
	}
	return nil
}

func (v SecretValue) validate() error {
	switch v.Kind {
	case SecretProvided:
		if v.Format != "" || v.Length != 0 {
			return fmt.Errorf("the provided secret value %s has no format", v.Name)
		}
	case SecretGenerated:
		if !slices.Contains([]string{FormatAlphanumeric, FormatHex, FormatBase64, FormatUUID}, v.Format) || v != boundedValue(v) {
			return fmt.Errorf("the generated secret value %s needs a format and a length StackKits makes", v.Name)
		}
	default:
		return fmt.Errorf("the secret value %s is generated or provided", v.Name)
	}
	return nil
}

// generated is the value as a document declares it.
func (v SecretValue) generated() contract.GeneratedSecret {
	return contract.GeneratedSecret{Name: v.Name, Format: v.Format, Length: v.Length, SignIn: v.SignIn}
}

func (p Profile) validate() error {
	if strings.TrimSpace(p.DisplayName) == "" || len(p.DisplayName) > 120 || len(p.Summary) > 400 || len(p.Icon) > 120 || len(p.Links) > 16 {
		return errors.New("the profile needs a display name and stays within its bounds")
	}
	for _, link := range p.Links {
		if !slices.Contains(profileLinkKinds, link.Kind) || strings.TrimSpace(link.Label) == "" || len(link.Label) > 120 {
			return errors.New("a profile link is a labelled guide, client, source or support link")
		}
		if (link.Kind == "client") != slices.Contains(profileLinkPlatforms, link.Platform) {
			return errors.New("a client link, and only that, names its platform")
		}
		if _, err := appcatalog.ValidatePublicHTTPSURL(link.URL); err != nil {
			return fmt.Errorf("profile link %s: %w", link.Label, err)
		}
	}
	return nil
}

func (e Evidence) validate() error {
	switch e.State {
	case EvidenceDraft:
		if e.StackKitsVersion != "" || e.Date != "" {
			return errors.New("a draft has no evidence yet")
		}
		return nil
	case EvidenceReviewed, EvidenceProven:
		if _, err := time.Parse(time.DateOnly, e.Date); err != nil || strings.TrimSpace(e.StackKitsVersion) == "" {
			return errors.New("a reviewed or proven recipe names its StackKits version and date")
		}
		return nil
	}
	return errors.New("the evidence of a recipe is draft, reviewed or proven")
}
