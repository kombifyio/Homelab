// Package wikipush delivers one Wiki source document to the person's Wiki,
// signed as the Homelab Runtime with a short-lived Ed25519 service-call token
// (AUTHENTICATION.md §8, the `homelab` caller). The target route is the agent
// host's `POST /v1/discussion/wiki/homelab`, which derives the tenant from the
// token's on-behalf-of owner and never from the body, and writes each server's
// facts into that server's Server Office Space. The runtime names no Space.
package wikipush

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"

	"github.com/kombifyio/homelab/internal/wikisource"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

const (
	// Caller is the service-call caller names this runtime.
	Caller = "homelab"
	// Target is the audience, the agent host.
	Target = "agents"
	// Scope is the one route authority this token carries.
	Scope = "wiki:homelab-source"
	// BodyLimit bounds the document one report pushes.
	BodyLimit = 4 << 20
)

// ErrRefused reports that the agent host verified the token and refused the
// document; the message names its reason code and never the token.
var ErrRefused = errors.New("wikipush: the Wiki refused this source document")

// Delivery is the agent host's answer: the Spaces that took the document, the
// Spaces that refused their share (with the reason code), and how many servers
// and receipts had no Server Office Space to land in.
type Delivery struct {
	Status   int      `json:"status"`
	Spaces   []string `json:"spaces,omitempty"`
	Failed   []string `json:"failed,omitempty"`
	Unrouted int      `json:"unrouted,omitempty"`
	Accepted bool     `json:"accepted"`
	Reason   string   `json:"reason,omitempty"`
}

type reportRequest struct {
	Document wikisource.Document `json:"document"`
}

type reportSpace struct {
	Space string `json:"space"`
	Code  string `json:"code,omitempty"`
}

type reportAnswer struct {
	Accepted bool          `json:"accepted"`
	Spaces   []reportSpace `json:"spaces"`
	Failed   []reportSpace `json:"failed"`
	Unrouted struct {
		Servers  int `json:"servers"`
		Receipts int `json:"receipts"`
	} `json:"unrouted"`
}

// answerLimit bounds the answer read; the agent host answers counts per Space,
// about 150 bytes each, so 200 Spaces stay far below it.
const answerLimit = 256 << 10

// Client pushes documents to one configured agent host origin.
type Client struct {
	origin string
	call   servicecall.Client
}

// New builds the client from the deployment configuration. origin must be an
// https origin without path, query, fragment or user info.
func New(origin, serviceName string, tokenTTL time.Duration) (*Client, error) {
	parsed, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("wikipush: a fixed https origin is required")
	}
	caller := strings.TrimSpace(serviceName)
	if caller == "" {
		caller = Caller
	}
	config, err := serviceauth.Apply(servicecall.Config{
		ServiceName: caller,
		Target:      Target,
		Scope:       Scope,
		TokenTTL:    tokenTTL,
	})
	if err != nil {
		return nil, err
	}
	if len(config.SigningKey) == 0 {
		return nil, errors.New("wikipush: an Ed25519 signing key is required")
	}
	call, err := servicecall.NewClient(config)
	if err != nil {
		return nil, err
	}
	return &Client{
		origin: parsed.Scheme + "://" + parsed.Host,
		call:   *call,
	}, nil
}

// Report pushes one document on behalf of owner. The owner is the token's
// on-behalf-of subject and never comes from the document body.
func (c *Client) Report(ctx context.Context, owner, org string, document wikisource.Document) (Delivery, error) {
	if c == nil {
		return Delivery{}, errors.New("wikipush: not configured")
	}
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return Delivery{}, errors.New("wikipush: an owner is required")
	}
	document.OwnerSubjectID = owner
	body, err := json.Marshal(reportRequest{Document: document})
	if err != nil {
		return Delivery{}, err
	}
	if len(body) > BodyLimit {
		return Delivery{}, fmt.Errorf("wikipush: document exceeds %d bytes", BodyLimit)
	}
	endpoint := c.origin + "/v1/discussion/wiki/homelab"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Delivery{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.call.Do(ctx, request, &servicecall.OnBehalfOf{Sub: owner, OrgID: strings.TrimSpace(org)})
	if err != nil {
		return Delivery{}, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, answerLimit+1))
	delivery := Delivery{Status: response.StatusCode}
	var answer reportAnswer
	switch {
	case err != nil:
		delivery.Reason = "answer_unreadable"
	case len(raw) > answerLimit:
		delivery.Reason = "answer_too_large"
	case json.Unmarshal(raw, &answer) != nil:
		delivery.Reason = fmt.Sprintf("status_%d_answer_undecodable", response.StatusCode)
	}
	for _, space := range answer.Spaces {
		if space.Space != "" {
			delivery.Spaces = append(delivery.Spaces, space.Space)
		}
	}
	for _, space := range answer.Failed {
		if space.Space != "" {
			delivery.Failed = append(delivery.Failed, space.Space+":"+space.Code)
		}
	}
	delivery.Unrouted = answer.Unrouted.Servers + answer.Unrouted.Receipts
	if delivery.Reason == "" && (response.StatusCode < 200 || response.StatusCode >= 300 || !answer.Accepted) {
		delivery.Reason = fmt.Sprintf("status_%d", response.StatusCode)
	}
	if delivery.Reason != "" {
		return delivery, fmt.Errorf("%w: %s", ErrRefused, delivery.Reason)
	}
	delivery.Accepted = true
	return delivery, nil
}
