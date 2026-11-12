package secrets

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Export envelopes carry variable values inside an export file (issue #95). The values are
// sealed with a key derived from a passphrase the user chooses, never with an org DEK, so the
// file can be imported on another panel. Plaintext exists only inside this package.

// EnvelopeAlg names the only envelope format.
const EnvelopeAlg = "scrypt+aes-256-gcm"

// Passphrase bounds. The minimum is a floor, not a strength check.
const (
	MinPassphrase = 12
	MaxPassphrase = 1024
)

// The only scrypt cost produced and accepted (about 32 MiB, well under a second): a crafted file
// cannot make the panel spend more memory or CPU per open than an export does.
const (
	exportScryptN = 1 << 15
	exportScryptR = 8
	exportScryptP = 1
)

// MaxEnvelopeValues bounds one envelope.
const MaxEnvelopeValues = 5000

// kdfSlots bounds concurrent key derivations panel-wide (each takes about 32 MiB).
var kdfSlots = make(chan struct{}, 2)

// ErrExportEdited means the passphrase opened the envelope but the document's settings are not
// the ones it was sealed with: its values must not be attached to settings someone changed.
var ErrExportEdited = errors.New("the file's settings were changed after it was exported")

// Envelope is the sealed block of an export file.
type Envelope struct {
	Alg        string `json:"alg"`
	KDF        KDF    `json:"kdf"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

// KDF holds the scrypt parameters and salt.
type KDF struct {
	Name string `json:"name"`
	N    int    `json:"n"`
	R    int    `json:"r"`
	P    int    `json:"p"`
	Salt []byte `json:"salt"`
}

// ExportRef asks for one stored variable to be sealed under Ref (a name in the export file).
type ExportRef struct {
	Ref           string
	EnvironmentID string
	VariableID    string
}

// envelopeAAD binds the ciphertext to the envelope format and the document's apiVersion; the
// sealed plaintext also carries the digest of the document's settings (sealedBody).
func envelopeAAD(apiVersion string) []byte {
	return []byte("berth-export-v1|" + EnvelopeAlg + "|" + apiVersion)
}

// ValidPassphrase reports whether p may protect an export.
func ValidPassphrase(p string) error {
	n := utf8.RuneCountInString(p)
	if n < MinPassphrase || len(p) > MaxPassphrase {
		return fmt.Errorf("passphrase must be %d to %d characters: %w", MinPassphrase, MaxPassphrase, core.ErrInvalid)
	}
	return nil
}

// SealExport decrypts the referenced user variables of os's org and seals them under the
// passphrase. Like RevealVariable, each row is reloaded through the org-scoped store and
// variables of platform services are refused (core.ErrNotFound). The caller enforces role,
// rate limits and auditing.
//
// digest identifies the document's settings (portable.Document.Digest): OpenExport refuses
// the values when the document no longer has that digest.
func (b *Box) SealExport(ctx context.Context, os store.OrgStore, refs []ExportRef, passphrase, apiVersion, digest string) (*Envelope, error) {
	if err := ValidPassphrase(passphrase); err != nil {
		return nil, err
	}
	if len(refs) > MaxEnvelopeValues {
		return nil, fmt.Errorf("at most %d variables per export: %w", MaxEnvelopeValues, core.ErrInvalid)
	}
	if digest == "" {
		return nil, fmt.Errorf("secrets: export digest required: %w", core.ErrInvalid)
	}
	// The key first: a request queued for a KDF slot holds no plaintext while it waits.
	env := &Envelope{Alg: EnvelopeAlg, KDF: KDF{Name: "scrypt", N: exportScryptN, R: exportScryptR, P: exportScryptP, Salt: make([]byte, 16)}}
	if _, err := rand.Read(env.KDF.Salt); err != nil {
		return nil, fmt.Errorf("secrets: salt: %w", err)
	}
	key, err := deriveExportKey(ctx, passphrase, env.KDF)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	a, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	byEnv := map[string][]ExportRef{}
	var order []string
	for _, r := range refs {
		if _, ok := byEnv[r.EnvironmentID]; !ok {
			order = append(order, r.EnvironmentID)
		}
		byEnv[r.EnvironmentID] = append(byEnv[r.EnvironmentID], r)
	}
	values := map[string]string{}
	defer func() {
		for k := range values {
			delete(values, k)
		}
	}()
	platform := map[string]bool{}
	for _, envID := range order {
		e, err := os.Environment(ctx, envID)
		if err != nil {
			return nil, err
		}
		vars, err := os.Variables(ctx, envID)
		if err != nil {
			return nil, err
		}
		byID := map[string]*core.Variable{}
		for i := range vars {
			byID[vars[i].ID] = &vars[i]
		}
		for _, r := range byEnv[envID] {
			v := byID[r.VariableID]
			if v == nil || v.OrgID != os.OrgID() || v.EnvironmentID != e.ID || v.ProjectID != e.ProjectID {
				return nil, core.ErrNotFound
			}
			if v.ServiceID != "" {
				p, seen := platform[v.ServiceID]
				if !seen {
					svc, err := os.Service(ctx, v.ServiceID)
					if err != nil {
						return nil, err
					}
					p = svc.Platform != "" || svc.ProjectID != e.ProjectID
					platform[v.ServiceID] = p
				}
				if p {
					return nil, core.ErrNotFound
				}
			}
			if _, dup := values[r.Ref]; dup {
				return nil, fmt.Errorf("duplicate export reference: %w", core.ErrInvalid)
			}
			pt, err := b.DecryptVariable(ctx, v)
			if err != nil {
				return nil, err
			}
			values[r.Ref] = string(pt)
			clear(pt)
		}
	}
	plain, err := json.Marshal(sealedBody{Digest: digest, Values: values})
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	env.Nonce, env.Ciphertext, err = seal(a, plain, envelopeAAD(apiVersion))
	if err != nil {
		return nil, err
	}
	return env, nil
}

type sealedBody struct {
	Digest string            `json:"digest"`
	Values map[string]string `json:"values"`
}

func deriveExportKey(ctx context.Context, passphrase string, k KDF) ([]byte, error) {
	if k.Name != "scrypt" || k.N != exportScryptN || k.R != exportScryptR || k.P != exportScryptP || len(k.Salt) < 16 || len(k.Salt) > 64 {
		return nil, fmt.Errorf("unsupported key derivation parameters: %w", core.ErrInvalid)
	}
	select {
	case kdfSlots <- struct{}{}:
		defer func() { <-kdfSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	key, err := scrypt.Key([]byte(passphrase), k.Salt, k.N, k.R, k.P, keySize)
	if err != nil {
		return nil, fmt.Errorf("secrets: kdf: %w", core.ErrInvalid)
	}
	return key, nil
}

// OpenedExport holds the values of an opened envelope. They never leave this package: callers
// store them with StoreImported or compare them with ImportedEqual. Close clears them.
type OpenedExport struct {
	values map[string][]byte
}

// OpenExport authenticates and decrypts env. A wrong passphrase and a damaged envelope are the
// same error, which carries no detail; a document whose settings no longer have the sealed
// digest is ErrExportEdited.
func OpenExport(ctx context.Context, env *Envelope, passphrase, apiVersion, digest string) (*OpenedExport, error) {
	if env == nil || env.Alg != EnvelopeAlg {
		return nil, fmt.Errorf("unsupported secrets envelope: %w", core.ErrInvalid)
	}
	if digest == "" {
		return nil, fmt.Errorf("secrets: export digest required: %w", core.ErrInvalid)
	}
	if err := ValidPassphrase(passphrase); err != nil {
		return nil, err
	}
	key, err := deriveExportKey(ctx, passphrase, env.KDF)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	a, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	plain, err := open(a, env.Nonce, env.Ciphertext, envelopeAAD(apiVersion))
	if err != nil {
		return nil, fmt.Errorf("the passphrase is wrong or the file was changed: %w", core.ErrInvalid)
	}
	defer clear(plain)
	var body sealedBody
	if err := json.Unmarshal(plain, &body); err != nil || len(body.Values) > MaxEnvelopeValues {
		return nil, fmt.Errorf("the secrets envelope is malformed: %w", core.ErrInvalid)
	}
	if subtle.ConstantTimeCompare([]byte(body.Digest), []byte(digest)) != 1 {
		for k := range body.Values {
			delete(body.Values, k)
		}
		return nil, fmt.Errorf("%w: %w", ErrExportEdited, core.ErrInvalid)
	}
	o := &OpenedExport{values: make(map[string][]byte, len(body.Values))}
	for k, v := range body.Values {
		o.values[k] = []byte(v)
		delete(body.Values, k)
	}
	return o, nil
}

// Has reports whether the envelope holds a value for ref. A nil OpenedExport holds none.
func (o *OpenedExport) Has(ref string) bool {
	if o == nil {
		return false
	}
	_, ok := o.values[ref]
	return ok
}

// Size is the length in bytes of ref's value (0 when absent), so a caller can apply the
// variable API's size limit without seeing the value.
func (o *OpenedExport) Size(ref string) int {
	if o == nil {
		return 0
	}
	return len(o.values[ref])
}

// Len is the number of values held.
func (o *OpenedExport) Len() int {
	if o == nil {
		return 0
	}
	return len(o.values)
}

// Close clears the values.
func (o *OpenedExport) Close() {
	if o == nil {
		return
	}
	for k, v := range o.values {
		clear(v)
		delete(o.values, k)
	}
}

// StoreImported encrypts the value of ref into dst with dst's org DEK; dst's identity fields
// must be final (EncryptVariable).
func (b *Box) StoreImported(ctx context.Context, o *OpenedExport, ref string, dst *core.Variable) error {
	if !o.Has(ref) {
		return core.ErrNotFound
	}
	return b.EncryptVariable(ctx, dst, o.values[ref])
}

// ImportedEqual reports whether the stored variable cur already holds the value of ref.
func (b *Box) ImportedEqual(ctx context.Context, o *OpenedExport, ref string, cur *core.Variable) (bool, error) {
	if !o.Has(ref) {
		return false, core.ErrNotFound
	}
	pt, err := b.DecryptVariable(ctx, cur)
	if err != nil {
		return false, err
	}
	defer clear(pt)
	want := o.values[ref]
	return len(pt) == len(want) && subtle.ConstantTimeCompare(pt, want) == 1, nil
}
