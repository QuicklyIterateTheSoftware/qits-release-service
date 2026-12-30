package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
)

// The signing key's doors (qits-4180, epic qits-2397) have no Java
// equivalent.

func (a API) getSigningKey(ctx context.Context, _ apigen.GetSigningKeyCall) (none apigen.GetSigningKeyAnswer, _ error) {
	k, err := a.Keys.Get(ctx)
	if err != nil {
		return none, keyProblem(err)
	}
	return apigen.GetSigningKey200(k), nil
}

func (a API) createSigningKey(ctx context.Context, _ apigen.CreateSigningKeyCall) (none apigen.CreateSigningKeyAnswer, _ error) {
	k, err := a.Keys.Create(ctx, requests.CallerFrom(ctx).AdminName())
	if err != nil {
		return none, keyProblem(err)
	}
	return apigen.CreateSigningKey201(k), nil
}

func (a API) importSigningKey(ctx context.Context, call apigen.ImportSigningKeyCall) (none apigen.ImportSigningKeyAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	// The PKCS#12 keystore, base64.
	keystore, err := base64.StdEncoding.DecodeString(b.Keystore)
	if err != nil {
		keystore, err = base64.RawStdEncoding.DecodeString(b.Keystore)
	}
	if err != nil || len(keystore) == 0 {
		return none, &requests.Problem{Status: http.StatusBadRequest, Code: "invalid-keystore",
			Message: "keystore is not a PKCS#12 keystore in base64."}
	}
	k, created, err := a.Keys.Import(ctx, keystore, b.Password, requests.CallerFrom(ctx).AdminName())
	switch {
	case err != nil:
		return none, keyProblem(err)
	case created:
		return apigen.ImportSigningKey201(k), nil
	}
	return apigen.ImportSigningKey200(k), nil
}

// exportSigningKey takes the stored key's certificateSha256 as the confirmation.
func (a API) exportSigningKey(ctx context.Context, call apigen.ExportSigningKeyCall) (none apigen.ExportSigningKeyAnswer, _ error) {
	b, err := calls.Body(call.Body)
	if err != nil {
		return none, err
	}
	e, err := a.Keys.Export(ctx, b.Confirm, requests.CallerFrom(ctx).AdminName())
	if err != nil {
		return none, keyProblem(err)
	}
	return apigen.ExportSigningKey200(e), nil
}

func (a API) getDaemonSigningKeys(ctx context.Context, _ apigen.GetDaemonSigningKeysCall) (none apigen.GetDaemonSigningKeysAnswer, _ error) {
	ks, err := a.Keys.ListDaemonKeys(ctx)
	if err != nil {
		return none, keyProblem(err)
	}
	return apigen.GetDaemonSigningKeys200(ks), nil
}

func (a API) rotateDaemonSigningKey(ctx context.Context, _ apigen.RotateDaemonSigningKeyCall) (none apigen.RotateDaemonSigningKeyAnswer, _ error) {
	k, err := a.Keys.RotateDaemonKey(ctx, requests.CallerFrom(ctx).AdminName())
	if err != nil {
		return none, keyProblem(err)
	}
	return apigen.RotateDaemonSigningKey201(k), nil
}

func (a API) retireDaemonSigningKey(ctx context.Context, call apigen.RetireDaemonSigningKeyCall) (none apigen.RetireDaemonSigningKeyAnswer, _ error) {
	err := a.Keys.RetireDaemonKey(ctx, call.Fingerprint())
	if errors.Is(err, signingkeys.ErrNoKey) {
		return none, &requests.Problem{Status: http.StatusNotFound, Code: "no-signing-key",
			Message: "No non-retired daemon signing key with that fingerprint is stored."}
	}
	if err != nil {
		return none, keyProblem(err)
	}
	return apigen.RetireDaemonSigningKey204(), nil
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
	case errors.Is(err, signingkeys.ErrActiveKey):
		return problem(http.StatusConflict, "active-signing-key",
			"The active daemon signing key cannot be retired; rotate to a new key first.")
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
