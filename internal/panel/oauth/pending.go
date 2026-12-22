package oauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
)

// Pending sign-ins live in memory: they are short-lived, a panel restart only makes the CLI
// start over, and nothing in them is worth a migration.

// Kind tells the consent page which flow started the request.
type Kind string

const (
	KindDevice  Kind = "device"
	KindBrowser Kind = "browser"
)

// Origin is what the consent page shows about who started the sign-in.
type Origin struct {
	IP         string `json:"ip"`
	UserAgent  string `json:"user_agent"`
	DeviceName string `json:"device_name"`
}

// Pending is the consent page's view of a sign-in waiting for the user.
type Pending struct {
	ID       string `json:"id"`
	Kind     Kind   `json:"kind"`
	ClientID string `json:"client_id"`
	// Resource becomes the grant's audience: store.OAuthResourceMCP when the client sent
	// resource=<panel>/mcp (RFC 8707; required of third-party clients), else "".
	Resource string `json:"resource,omitempty"`
	// RedirectURI is where the browser flow returns to.
	RedirectURI string `json:"redirect_uri,omitempty"`
	// Scopes are the catalog scopes the client asked for; the user may narrow or widen them.
	Scopes    []string  `json:"scopes"`
	UserCode  string    `json:"user_code,omitempty"`
	Origin    Origin    `json:"origin"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// authRequest is an authorization-code request; op reads it through op.AuthRequest.
type authRequest struct {
	id           string
	clientID     string
	redirectURI  string
	state        string
	nonce        string
	scopes       []string
	responseType oidc.ResponseType
	responseMode oidc.ResponseMode
	challenge    *oidc.CodeChallenge
	subject      string
	authTime     time.Time
	done         bool
	grantID      string
	resource     string
}

func (a *authRequest) GetID() string                         { return a.id }
func (a *authRequest) GetACR() string                        { return "" }
func (a *authRequest) GetAMR() []string                      { return []string{"pwd"} }
func (a *authRequest) GetAudience() []string                 { return []string{a.clientID} }
func (a *authRequest) GetAuthTime() time.Time                { return a.authTime }
func (a *authRequest) GetClientID() string                   { return a.clientID }
func (a *authRequest) GetCodeChallenge() *oidc.CodeChallenge { return a.challenge }
func (a *authRequest) GetNonce() string                      { return a.nonce }
func (a *authRequest) GetRedirectURI() string                { return a.redirectURI }
func (a *authRequest) GetResponseType() oidc.ResponseType    { return a.responseType }
func (a *authRequest) GetResponseMode() oidc.ResponseMode    { return a.responseMode }
func (a *authRequest) GetScopes() []string                   { return a.scopes }
func (a *authRequest) GetState() string                      { return a.state }
func (a *authRequest) GetSubject() string                    { return a.subject }
func (a *authRequest) Done() bool                            { return a.done }

type entry struct {
	Pending
	auth       *authRequest // browser flow
	block      string       // what Origin.IP is limited as
	code       string       // browser flow, once the callback issued it
	deviceCode string       // device flow
	device     op.DeviceAuthorizationState
	lastPoll   time.Time
	approving  bool
	done       bool
	denied     bool
	grantID    string
}

// standardScopes are the OIDC scopes a client may always ask for; they are not grantable
// permissions and never reach a grant.
var standardScopes = []string{oidc.ScopeOpenID, oidc.ScopeEmail, oidc.ScopeProfile, oidc.ScopeOfflineAccess}

func catalogScopes(requested []string) []string {
	out := []string{}
	for _, s := range requested {
		if _, ok := LookupScope(s); ok && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// tokenScopes is what a token response reports: the standard scopes the client asked for
// plus what the user granted.
func tokenScopes(requested, granted []string) []string {
	out := []string{}
	for _, s := range requested {
		if slices.Contains(standardScopes, s) {
			out = append(out, s)
		}
	}
	return append(out, granted...)
}

const (
	pendingTTL = 10 * time.Minute
	// codeTTL bounds how long an issued authorization code can be exchanged.
	codeTTL = time.Minute
	// maxPending caps memory: device_authorization is unauthenticated.
	maxPending = 10000
	// maxPendingPerIP stops one address from filling maxPending and locking everyone else out.
	maxPendingPerIP = 20
	// issuedTTL bounds how long a finished device state waits for its token to be created.
	issuedTTL = time.Minute
)

var (
	errFull          = fmt.Errorf("too many pending sign-ins: %w", core.ErrQuotaExceeded)
	errTooManyFromIP = fmt.Errorf("too many pending sign-ins from this address: %w", core.ErrQuotaExceeded)
)

type pendingStore struct {
	mu       sync.Mutex
	now      func() time.Time
	byID     map[string]*entry
	byCode   map[string]string
	byDevice map[string]string
	byUser   map[string]string
	// issued maps a finished device state, as handed to op, to its grant until op asks for
	// the tokens: op passes the same pointer back to CreateAccessToken.
	issued    map[*op.DeviceAuthorizationState]issuedGrant
	lastSweep time.Time
}

type issuedGrant struct {
	grantID string
	at      time.Time
}

func newPendingStore(now func() time.Time) *pendingStore {
	return &pendingStore{now: now, byID: map[string]*entry{}, byCode: map[string]string{},
		byDevice: map[string]string{}, byUser: map[string]string{}, issued: map[*op.DeviceAuthorizationState]issuedGrant{}}
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("oauth: crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// NormalizeUserCode accepts what a person types: any case, with or without the dash.
func NormalizeUserCode(c string) string {
	c = strings.ToUpper(c)
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, c)
}

// sweepLocked drops expired entries at most every few seconds.
func (p *pendingStore) sweepLocked(t time.Time) {
	if t.Sub(p.lastSweep) < 5*time.Second {
		return
	}
	p.lastSweep = t
	for id, e := range p.byID {
		if !t.Before(e.ExpiresAt) {
			p.removeLocked(id)
		}
	}
	for st, g := range p.issued {
		if t.Sub(g.at) > issuedTTL {
			delete(p.issued, st)
		}
	}
}

func (p *pendingStore) removeLocked(id string) {
	e, ok := p.byID[id]
	if !ok {
		return
	}
	delete(p.byID, id)
	if e.code != "" {
		delete(p.byCode, e.code)
	}
	if e.deviceCode != "" {
		delete(p.byDevice, e.deviceCode)
	}
	if e.UserCode != "" {
		delete(p.byUser, NormalizeUserCode(e.UserCode))
	}
}

func (p *pendingStore) addLocked(e *entry) error {
	t := p.now()
	p.sweepLocked(t)
	if len(p.byID) >= maxPending {
		return errFull
	}
	if e.Origin.IP != "" {
		n := 0
		e.block = auth.ClientBlock(e.Origin.IP)
		for _, o := range p.byID {
			if o.block == e.block && t.Before(o.ExpiresAt) {
				n++
			}
		}
		if n >= maxPendingPerIP {
			return errTooManyFromIP
		}
	}
	e.ID = randomID(18)
	e.CreatedAt = t
	if e.ExpiresAt.IsZero() {
		e.ExpiresAt = t.Add(pendingTTL)
	}
	p.byID[e.ID] = e
	return nil
}

func (p *pendingStore) addAuth(ctx context.Context, req *oidc.AuthRequest, resource string) (*authRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := &authRequest{
		clientID:     req.ClientID,
		redirectURI:  req.RedirectURI,
		state:        req.State,
		nonce:        req.Nonce,
		scopes:       slices.Clone(req.Scopes),
		responseType: req.ResponseType,
		responseMode: req.ResponseMode,
		resource:     resource,
	}
	if req.CodeChallenge != "" {
		a.challenge = &oidc.CodeChallenge{Challenge: req.CodeChallenge, Method: req.CodeChallengeMethod}
	}
	e := &entry{Pending: Pending{Kind: KindBrowser, ClientID: req.ClientID, Resource: resource, RedirectURI: req.RedirectURI,
		Scopes: catalogScopes(req.Scopes), Origin: originFrom(ctx)}, auth: a}
	if err := p.addLocked(e); err != nil {
		return nil, err
	}
	a.id = e.ID
	c := *a
	return &c, nil
}

func (p *pendingStore) addDevice(ctx context.Context, clientID, deviceCode, userCode string, expires time.Time, scopes []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, dup := p.byUser[NormalizeUserCode(userCode)]; dup {
		return fmt.Errorf("user code collision: %w", core.ErrConflict)
	}
	// expires is op's, on the wall clock it checks it against; the entry expires on ours.
	e := &entry{
		Pending:    Pending{Kind: KindDevice, ClientID: clientID, Scopes: catalogScopes(scopes), UserCode: userCode, Origin: originFrom(ctx)},
		deviceCode: deviceCode,
		device:     op.DeviceAuthorizationState{ClientID: clientID, Audience: []string{clientID}, Scopes: slices.Clone(scopes), Expires: expires},
	}
	if err := p.addLocked(e); err != nil {
		return err
	}
	p.byDevice[deviceCode] = e.ID
	p.byUser[NormalizeUserCode(userCode)] = e.ID
	return nil
}

func errPending() error { return fmt.Errorf("sign-in request: %w", core.ErrNotFound) }

// liveLocked returns an entry the user can still act on.
func (p *pendingStore) liveLocked(id string) (*entry, error) {
	e, ok := p.byID[id]
	if !ok || e.done || e.denied || e.approving || !p.now().Before(e.ExpiresAt) {
		return nil, errPending()
	}
	return e, nil
}

func (p *pendingStore) get(id string) (*Pending, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, err := p.liveLocked(id)
	if err != nil {
		return nil, err
	}
	v := e.Pending
	v.Scopes = slices.Clone(v.Scopes)
	return &v, nil
}

func (p *pendingStore) byUserCode(code string) (*Pending, error) {
	p.mu.Lock()
	id, ok := p.byUser[NormalizeUserCode(code)]
	p.mu.Unlock()
	if !ok {
		return nil, errPending()
	}
	return p.get(id)
}

// beginApproval reserves the entry so a second approval of the same request fails.
func (p *pendingStore) beginApproval(id string) (Pending, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, err := p.liveLocked(id)
	if err != nil {
		return Pending{}, err
	}
	e.approving = true
	return e.Pending, nil
}

func (p *pendingStore) abortApproval(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byID[id]; ok {
		e.approving = false
	}
}

func (p *pendingStore) finishApproval(id, userID, grantID string, granted []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byID[id]
	if !ok {
		return
	}
	t := p.now()
	e.approving, e.done, e.grantID = false, true, grantID
	if e.auth != nil {
		e.auth.done, e.auth.subject, e.auth.authTime, e.auth.grantID = true, userID, t, grantID
		e.auth.scopes = tokenScopes(e.auth.scopes, granted)
		if e.ExpiresAt.After(t.Add(codeTTL)) {
			e.ExpiresAt = t.Add(codeTTL)
		}
		return
	}
	e.device.Done, e.device.Subject, e.device.AuthTime, e.device.AMR = true, userID, t, []string{"pwd"}
	e.device.Scopes = tokenScopes(e.device.Scopes, granted)
}

// deny ends the request. For the browser flow it returns the request so the caller can send
// the browser back to the client with access_denied.
func (p *pendingStore) deny(id string) (*authRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, err := p.liveLocked(id)
	if err != nil {
		return nil, err
	}
	if e.auth != nil {
		a := *e.auth
		p.removeLocked(id)
		return &a, nil
	}
	e.denied, e.device.Denied = true, true
	return nil, nil
}

func (p *pendingStore) authByID(id string) (*authRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byID[id]
	if !ok || e.Kind != KindBrowser || !p.now().Before(e.ExpiresAt) {
		return nil, errPending()
	}
	a := *e.auth
	return &a, nil
}

func (p *pendingStore) saveCode(id, code string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byID[id]
	if !ok || e.Kind != KindBrowser || !e.done || e.code != "" {
		return errPending()
	}
	e.code = code
	p.byCode[code] = id
	return nil
}

// authByCode consumes the code: a code is exchanged at most once.
func (p *pendingStore) authByCode(code string) (*authRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, ok := p.byCode[code]
	if !ok {
		return nil, errPending()
	}
	delete(p.byCode, code)
	e, ok := p.byID[id]
	if !ok || !e.done || !p.now().Before(e.ExpiresAt) {
		return nil, errPending()
	}
	e.code = ""
	a := *e.auth
	return &a, nil
}

func (p *pendingStore) remove(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeLocked(id)
}

// deviceState answers a poll. A finished state is handed out exactly once.
func (p *pendingStore) deviceState(clientID, deviceCode string, interval time.Duration) (*op.DeviceAuthorizationState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, ok := p.byDevice[deviceCode]
	if !ok {
		return nil, errPending()
	}
	e := p.byID[id]
	if e.ClientID != clientID {
		return nil, errPending()
	}
	t := p.now()
	if !e.done && !e.denied && !e.lastPoll.IsZero() && t.Sub(e.lastPoll) < interval {
		e.lastPoll = t
		// op turns a deadline error into slow_down.
		return nil, context.DeadlineExceeded
	}
	e.lastPoll = t
	st := e.device
	if e.done || e.denied || !t.Before(e.ExpiresAt) {
		p.removeLocked(id)
	}
	if e.done {
		p.issued[&st] = issuedGrant{grantID: e.grantID, at: t}
	}
	return &st, nil
}

func (p *pendingStore) takeIssued(st *op.DeviceAuthorizationState) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g, ok := p.issued[st]
	delete(p.issued, st)
	return g.grantID, ok
}

type originKey struct{}

// withOrigin is set by an interceptor in front of op so storage calls know who is asking.
func withOrigin(ctx context.Context, o Origin) context.Context {
	return context.WithValue(ctx, originKey{}, o)
}

func originFrom(ctx context.Context) Origin {
	o, _ := ctx.Value(originKey{}).(Origin)
	return o
}
