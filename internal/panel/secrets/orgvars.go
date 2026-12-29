package secrets

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// OrgVariableAAD binds an org variable's ciphertext to its org and key, domain-separated from
// environment variables and other org secrets.
func OrgVariableAAD(v *core.OrgVariable) []byte {
	return []byte("berth-org-variable-v1|" + v.OrgID + "|" + v.Key)
}

// EncryptOrgVariable sets v.Ciphertext, v.Nonce and v.Last4 from value. v.OrgID and v.Key
// must be final: they form the AAD.
func (b *Box) EncryptOrgVariable(ctx context.Context, v *core.OrgVariable, value []byte) error {
	if v.OrgID == "" || v.Key == "" {
		return fmt.Errorf("secrets: org variable %s: org and key required: %w", v.Key, core.ErrInvalid)
	}
	a, err := b.dek(ctx, v.OrgID)
	if err != nil {
		return err
	}
	nonce, ct, err := seal(a, value, OrgVariableAAD(v))
	if err != nil {
		return err
	}
	v.Nonce, v.Ciphertext, v.Last4 = nonce, ct, Last4(string(value))
	return nil
}

func (b *Box) decryptOrgVariable(ctx context.Context, v *core.OrgVariable) ([]byte, error) {
	a, err := b.dek(ctx, v.OrgID)
	if err != nil {
		return nil, err
	}
	pt, err := open(a, v.Nonce, v.Ciphertext, OrgVariableAAD(v))
	if err != nil {
		return nil, fmt.Errorf("org variable %s (%s): %w", v.Key, v.ID, err)
	}
	return pt, nil
}

// RevealOrgVariable decrypts one explicitly requested org variable. The caller enforces role,
// CSRF, rate limits and auditing.
func (b *Box) RevealOrgVariable(ctx context.Context, os store.OrgStore, id string) (string, error) {
	v, err := os.OrgVariable(ctx, id)
	if err != nil {
		return "", err
	}
	if v.OrgID != os.OrgID() {
		return "", core.ErrNotFound
	}
	pt, err := b.decryptOrgVariable(ctx, v)
	if err != nil {
		return "", err
	}
	defer clear(pt)
	return string(pt), nil
}

// orgRef matches an explicit reference to an org variable inside an environment or service
// variable's value: ${{ org.NAME }}.
var orgRef = regexp.MustCompile(`\$\{\{\s*org\.([A-Za-z_][A-Za-z0-9_.-]{0,127})\s*\}\}`)

// orgLayer is the org variables a service sees in env, decrypted on demand. Only variables
// whose scope and environment class admit the service are ever decrypted.
type orgLayer struct {
	b    *Box
	vars map[string]*core.OrgVariable
	vals map[string]string
	used map[string]bool // keys whose values reached the result (for redaction)
}

func (b *Box) loadOrgLayer(ctx context.Context, os store.OrgStore, env *core.Environment, svc *core.Service) (*orgLayer, error) {
	l := &orgLayer{b: b, vars: map[string]*core.OrgVariable{}, vals: map[string]string{}, used: map[string]bool{}}
	if svc == nil {
		return l, nil
	}
	all, err := os.OrgVariables(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		v := &all[i]
		if v.OrgID == os.OrgID() && v.AppliesTo(env, svc) {
			l.vars[v.Key] = v
		}
	}
	return l, nil
}

func (l *orgLayer) value(ctx context.Context, key string) (string, bool, error) {
	if s, ok := l.vals[key]; ok {
		return s, true, nil
	}
	v, ok := l.vars[key]
	if !ok {
		return "", false, nil
	}
	pt, err := l.b.decryptOrgVariable(ctx, v)
	if err != nil {
		return "", false, err
	}
	s := string(pt)
	clear(pt)
	l.vals[key] = s
	return s, true, nil
}

// expand replaces ${{ org.NAME }} with the value of an org variable that applies to this
// service. A reference to one that does not apply (another project, previews not allowed, no
// such key) stays literal, so it never resolves to a value outside the variable's scope.
func (l *orgLayer) expand(ctx context.Context, s string, buildOnly bool) (string, error) {
	if len(l.vars) == 0 || !strings.Contains(s, "${{") {
		return s, nil
	}
	matches := orgRef.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, m := range matches {
		b.WriteString(s[last:m[0]])
		full := s[m[0]:m[1]]
		key := s[m[2]:m[3]]
		if v, ok := l.vars[key]; buildOnly && (!ok || !v.BuildTime) {
			b.WriteString(full)
		} else {
			val, ok, err := l.value(ctx, key)
			if err != nil {
				return "", err
			}
			if !ok {
				b.WriteString(full)
			} else {
				l.used[key] = true
				b.WriteString(val)
			}
		}
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String(), nil
}
