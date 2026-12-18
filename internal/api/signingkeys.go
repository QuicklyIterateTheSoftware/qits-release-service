package api

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
)

// The signing key's doors (qits-4180, epic qits-2397) have no Java
// equivalent. Reading what key there is takes the request reads' roles;
// making, importing and exporting it are a person's admin sign-in only:
// qits:admin-agent, the desk and agents are refused, as an agent must never
// hold the key.

const taskSigningKeys = "qits-4180"

const signingKey = Prefix + "/signing-keys/" + signingkeys.KindAndroid

// keyAdmins: the signing key's writes and its export.
var keyAdmins = []string{Admin}

var signingKeysTable = Table{"SigningKeys", []Route{
	{Method: "GET", Path: signingKey, Roles: callers, Task: taskSigningKeys},
	{Method: "POST", Path: signingKey, Roles: keyAdmins, Task: taskSigningKeys},
	{Method: "PUT", Path: signingKey + "/keystore", Roles: keyAdmins, Task: taskSigningKeys},
	{Method: "POST", Path: signingKey + "/export", Roles: keyAdmins, Task: taskSigningKeys},
}}

// SigningKeyHandlers are the signing key's doors, by pattern.
func SigningKeyHandlers(k *signingkeys.Service, log *slog.Logger) map[string]http.Handler {
	h := keyHandlers{k}
	serve := func(fn func(*http.Request) (int, any, error)) http.Handler {
		return handlers{log: log}.serve(func(r *http.Request) (int, any, error) {
			status, body, err := fn(r)
			return status, body, keyProblem(err)
		})
	}
	return map[string]http.Handler{
		"GET " + signingKey:               serve(h.get),
		"POST " + signingKey:              serve(h.create),
		"PUT " + signingKey + "/keystore": serve(h.importKey),
		"POST " + signingKey + "/export":  serve(h.export),
	}
}

type keyHandlers struct{ k *signingkeys.Service }

type importBody struct {
	// Keystore is the PKCS#12 keystore, base64.
	Keystore string `json:"keystore"`
	Password string `json:"password"`
}

type exportBody struct {
	// Confirm is the stored key's certificateSha256: the confirmation.
	Confirm string `json:"confirm"`
}

func (h keyHandlers) get(r *http.Request) (int, any, error) {
	k, err := h.k.Get(r.Context())
	return http.StatusOK, k, err
}

func (h keyHandlers) create(r *http.Request) (int, any, error) {
	k, err := h.k.Create(r.Context(), requests.CallerFrom(r.Context()).Principal)
	return http.StatusCreated, k, err
}

func (h keyHandlers) importKey(r *http.Request) (int, any, error) {
	var b importBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	keystore, err := base64.StdEncoding.DecodeString(b.Keystore)
	if err != nil {
		keystore, err = base64.RawStdEncoding.DecodeString(b.Keystore)
	}
	if err != nil || len(keystore) == 0 {
		return 0, nil, &requests.Problem{Status: http.StatusBadRequest, Code: "invalid-keystore",
			Message: "keystore is not a PKCS#12 keystore in base64."}
	}
	k, created, err := h.k.Import(r.Context(), keystore, b.Password, requests.CallerFrom(r.Context()).Principal)
	if created {
		return http.StatusCreated, k, err
	}
	return http.StatusOK, k, err
}

func (h keyHandlers) export(r *http.Request) (int, any, error) {
	var b exportBody
	if err := decode(r, &b, true); err != nil {
		return 0, nil, err
	}
	e, err := h.k.Export(r.Context(), b.Confirm, requests.CallerFrom(r.Context()).Principal)
	return http.StatusOK, e, err
}

// keyProblem answers the signing key's refusals with their codes.
func keyProblem(err error) error {
	problem := func(status int, code, message string) error {
		return &requests.Problem{Status: status, Code: code, Message: message}
	}
	var exists *signingkeys.ExistsError
	var differs *signingkeys.DiffersError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, signingkeys.ErrSealingKeyMissing):
		return problem(http.StatusServiceUnavailable, "sealing-key-missing",
			"qits-release has no sealing key (the secret setting QITS_RELEASE_SEALING_KEY), so it can neither store nor read a signing key.")
	case errors.Is(err, signingkeys.ErrNoKey):
		return problem(http.StatusNotFound, "no-signing-key", "No Android signing key is stored.")
	case errors.As(err, &exists):
		return problem(http.StatusConflict, "signing-key-exists",
			"An Android signing key is stored already ("+exists.Stored+"); a signing key is never replaced.")
	case errors.As(err, &differs):
		return problem(http.StatusConflict, "signing-key-differs",
			"The stored Android signing key is "+differs.Stored+"; the offered keystore holds "+differs.Offered+
				". A signing key is never replaced: apps signed with one key can never be updated by another.")
	case errors.Is(err, signingkeys.ErrConfirmMismatch):
		return problem(http.StatusBadRequest, "confirm-mismatch",
			"confirm is not the stored key's certificateSha256; name the fingerprint to export the key.")
	case errors.Is(err, signingkeys.ErrInvalidKeystore):
		return problem(http.StatusBadRequest, "invalid-keystore", "The keystore was refused: "+err.Error()+".")
	}
	return err
}
