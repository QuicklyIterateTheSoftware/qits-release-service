// Package idptokens is this service's client of qits-idp's commissioned
// tokens, <idp>/api/tokens: opaque qits_tok_ values the edge introspects.
// The same client as qits-projects-goservice's. This service commissions one
// token per checkout step (internal/checkout) and deletes it when the step's
// lease ends. Only a client with qits:system may commission one,
// and this service's client is one; every call carries HTTP Basic with the
// service's own client id and secret.
//
// A token's value is answered once, by Commission. It is never logged and
// never part of an error.
package idptokens

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Issued is a commissioned token. Token is the value: never log it.
type Issued struct {
	TokenID, Token, Subject string
}

// String leaves the value out, so a log line of an Issued is safe.
func (i Issued) String() string {
	return "Issued[tokenId=" + i.TokenID + ", subject=" + i.Subject + "]"
}

// Live is one live token of this service's, as a listing reads it. Never a value.
type Live struct {
	TokenID, ContextKind, ContextID string
	// CreatedAt is the zero time when qits-idp answered none.
	CreatedAt time.Time
}

// ErrNotWired: the service has no client secret, so it can commission nothing.
var ErrNotWired = errors.New("idptokens: this service has no idp client secret")

// Client calls qits-idp's tokens API.
type Client struct {
	// BaseURL is the idp's base, e.g. https://idp.qits.<domain>/idp.
	BaseURL          string
	ClientID, Secret string
	HTTP             *http.Client
}

// New is a client of the idp at base, with Java's timeouts: 2 seconds to
// connect, 10 for the whole request (qits.projects.agent-credentials.request-timeout).
func New(base, clientID, secret string) *Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return &Client{BaseURL: strings.TrimRight(base, "/"), ClientID: clientID, Secret: secret,
		HTTP: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: dialer.DialContext}}}
}

func (c *Client) enabled() bool { return c != nil && strings.TrimSpace(c.Secret) != "" }

// MaxExpiresIn is the longest life qits-idp gives a commissioned token
// (qits.idp.token-max-expires-in-seconds).
const MaxExpiresIn = 24 * time.Hour

// Commission commissions a token of kind for contextID with claims (left out
// when empty), allowed to push gitRefs (an empty list: nothing), that ends
// after expiresIn (none when 0; at most MaxExpiresIn).
//
// An idp older than the repository claim refuses it with 400 naming it
// (its GRANTABLE list); the token is then asked once more without that
// claim, as tokens were before. An idp older than expiresIn ignores the
// field and issues a token that lives until it is deleted, as before. Any
// other refusal is an error.
func (c *Client) Commission(ctx context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (Issued, error) {
	if !c.enabled() {
		return Issued{}, ErrNotWired
	}
	issued, err := c.CommissionBound(ctx, kind, contextID, claims, gitRefs, expiresIn)
	if errors.Is(err, ErrRepositoryRefused) {
		without := map[string]string{}
		for k, v := range claims {
			if k != "repository" {
				without[k] = v
			}
		}
		issued, _, _, err = c.commission(ctx, kind, contextID, without, gitRefs, expiresIn)
	}
	return issued, err
}

// ErrRepositoryRefused: qits-idp does not take the repository claim (it is
// older than that claim).
var ErrRepositoryRefused = errors.New("idptokens: qits-idp does not take the repository claim")

// CommissionBound is Commission without the fallback: a token whose
// repository claim the idp refuses is not issued at all, and the error is
// ErrRepositoryRefused. A token that must never reach more than its one
// repository (a submodule step's) is asked for this way.
func (c *Client) CommissionBound(ctx context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (Issued, error) {
	if !c.enabled() {
		return Issued{}, ErrNotWired
	}
	issued, status, answer, err := c.commission(ctx, kind, contextID, claims, gitRefs, expiresIn)
	if status == http.StatusBadRequest && claims["repository"] != "" && strings.Contains(string(answer), "repository") {
		return Issued{}, fmt.Errorf("%w: %v", ErrRepositoryRefused, err)
	}
	return issued, err
}

func (c *Client) commission(ctx context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (Issued, int, []byte, error) {
	body := map[string]any{"contextKind": kind, "contextId": contextID, "gitRefs": append([]string{}, gitRefs...)}
	if len(claims) > 0 {
		body["claims"] = claims
	}
	if expiresIn > 0 {
		body["expiresIn"] = int64(min(expiresIn, MaxExpiresIn).Seconds())
	}
	raw, _ := json.Marshal(body)
	doing := "commissioning a " + kind + " token for " + contextID
	status, answer, err := c.do(ctx, http.MethodPost, "", raw)
	switch {
	case err != nil:
		return Issued{}, 0, nil, fmt.Errorf("idptokens: qits-idp unreachable %s: %w", doing, err)
	case status != http.StatusCreated && status != http.StatusOK:
		return Issued{}, status, answer, fmt.Errorf("idptokens: qits-idp answered %d %s", status, doing)
	}
	var out struct {
		TokenID string `json:"tokenId"`
		Token   string `json:"token"`
		Subject string `json:"subject"`
	}
	if json.Unmarshal(answer, &out) != nil || blank(out.TokenID) || blank(out.Token) || blank(out.Subject) {
		return Issued{}, status, nil, fmt.Errorf("idptokens: qits-idp answered a token commission for %s with no usable token", contextID)
	}
	return Issued{TokenID: out.TokenID, Token: out.Token, Subject: out.Subject}, status, nil, nil
}

// Delete deletes a token; true when it is gone (404 counts). One attempt: a
// failure is left for the reconcile.
func (c *Client) Delete(ctx context.Context, tokenID string) bool {
	if !c.enabled() || blank(tokenID) {
		return false
	}
	status, _, err := c.do(ctx, http.MethodDelete, "/"+url.PathEscape(tokenID), nil)
	return err == nil && (status == http.StatusNoContent || status == http.StatusOK || status == http.StatusNotFound)
}

// List answers every live token this service owns; ok is false when it could
// not be read, which is not the same as an empty list: a reconcile deletes
// from the answer, so a failed listing must delete nothing.
func (c *Client) List(ctx context.Context) (live []Live, ok bool) {
	if !c.enabled() {
		return nil, false
	}
	status, answer, err := c.do(ctx, http.MethodGet, "", nil)
	if err != nil || status != http.StatusOK {
		return nil, false
	}
	var rows []struct {
		TokenID     string `json:"tokenId"`
		ContextKind string `json:"contextKind"`
		ContextID   string `json:"contextId"`
		CreatedAt   string `json:"createdAt"`
	}
	if json.Unmarshal(answer, &rows) != nil {
		return nil, false
	}
	live = []Live{}
	for _, r := range rows {
		if blank(r.TokenID) {
			continue
		}
		created, _ := time.Parse(time.RFC3339Nano, r.CreatedAt)
		live = append(live, Live{TokenID: r.TokenID, ContextKind: r.ContextKind, ContextID: r.ContextID, CreatedAt: created})
	}
	return live, true
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/api/tokens"+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.SetBasicAuth(c.ClientID, c.Secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	return res.StatusCode, raw, err
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }
