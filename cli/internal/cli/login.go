package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

var errAlreadySignedIn = errors.New("already signed in; run berth login --scopes <scope> to add permissions (the sign-in page can also switch to another account), or berth logout to sign out")

// signInFlow runs the browser or device flow and returns the new token.
type signInFlow func(ctx context.Context, cfg *oauth2.Config) (*oauth2.Token, error)

// grantInfo is what /me says about the sign-in behind the saved credentials.
type grantInfo struct {
	Email  string
	ID     string
	Scopes []string
	Orgs   int
}

// currentGrant reads /me with the saved credentials.
func currentGrant(ctx context.Context, s store, panel string, h *http.Client) (*grantInfo, error) {
	res, _, err := send(ctx, s, panel, h, "GET", "/me", nil, 0, "", "application/json")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return readGrant(res.Body)
}

// grantFor reads /me with a token that is not saved yet (the new sign-in, before the switch).
func grantFor(ctx context.Context, h *http.Client, panel string, token *oauth2.Token) (*grantInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", panel+"/api/v1/me", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	req.Header.Set("Accept", "application/json")
	res, err := h.Do(req)
	if err != nil {
		return nil, errors.New("could not read the new sign-in")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("could not read the new sign-in")
	}
	return readGrant(res.Body)
}

func readGrant(body io.Reader) (*grantInfo, error) {
	var me struct {
		User struct {
			Email string `json:"email"`
		} `json:"user"`
		Grant *struct {
			ID     string   `json:"id"`
			Scopes []string `json:"scopes"`
			OrgIDs []string `json:"org_ids"`
		} `json:"grant"`
	}
	if err := json.NewDecoder(io.LimitReader(body, 1<<20)).Decode(&me); err != nil || me.Grant == nil {
		return nil, errors.New("panel answered /me without a grant")
	}
	// Only scope-shaped names are kept: they go into the next authorization request.
	scopes := slices.DeleteFunc(me.Grant.Scopes, func(s string) bool { return !scopeToken.MatchString(s) })
	return &grantInfo{Email: sanitize(me.User.Email), ID: sanitize(me.Grant.ID), Scopes: scopes, Orgs: len(me.Grant.OrgIDs)}, nil
}

// beyondDefaults is the part of scopes a one-click sign-in does not grant on its own.
func beyondDefaults(scopes []string) []string {
	return slices.DeleteFunc(slices.Clone(scopes), func(s string) bool { return slices.Contains(defaultScopes, s) })
}

// signIn signs in to panel. When already signed in (only with extra scopes), it is a new
// sign-in that replaces the current one: the browser or device flow runs without the
// credential lock, so other commands keep using the current sign-in meanwhile; only the switch
// (re-read, save, revoke the old grant) holds it.
func signIn(ctx context.Context, s store, panel string, h *http.Client, extra string, flow signInFlow, out, errOut io.Writer) error {
	_, statErr := os.Stat(s.path(panel))
	signedIn := statErr == nil
	if signedIn && strings.TrimSpace(extra) == "" {
		return errAlreadySignedIn
	}
	var before *grantInfo
	// startID is the saved sign-in's grant: the switch replaces it only if it is still the one saved.
	startID := ""
	if signedIn {
		if c, err := s.read(panel); err == nil {
			startID = c.GrantID
		}
		var err error
		if before, err = currentGrant(ctx, s, panel, h); err != nil {
			fmt.Fprintln(errOut, "Could not read your current permissions; the new sign-in grants only what you tick on the sign-in page, so check it carefully.")
		}
		fmt.Fprintln(errOut, "Already signed in: starting a new sign-in with the requested permissions. The current sign-in keeps working until the new one is saved; then it is revoked.")
		if before != nil {
			if keep := beyondDefaults(before.Scopes); len(keep) > 0 {
				fmt.Fprintf(errOut, "Your current permissions %s are offered again unticked; tick the ones you want to keep (high-risk ones under Customize access).\n", strings.Join(keep, ", "))
			}
		}
	}
	var previous []string
	if before != nil {
		previous = before.Scopes
	}
	cfg, revokeEndpoint, err := discover(ctx, h, panel, requestScopes(previous, extra))
	if err != nil {
		return err
	}
	token, err := flow(authContext(ctx, h), cfg)
	if err != nil {
		return err
	}
	// The new grant must not outlive a failure below: revoke it whatever ended the command.
	discard := func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = revokeToken(cleanup, h, revokeEndpoint, token)
	}
	if token.AccessToken == "" || !strings.EqualFold(token.TokenType, "Bearer") || token.RefreshToken == "" {
		discard()
		return errors.New("panel returned an incomplete OAuth token response")
	}
	// The new grant's id goes into the credentials; without it a later switch cannot prove it
	// replaces this sign-in and treats it like credentials saved before grant ids existed.
	after, _ := grantFor(ctx, h, panel, token)
	newID := ""
	if after != nil {
		newID = after.ID
	}
	if err := switchCredentials(ctx, s, panel, h, revokeEndpoint, &credentials{
		Panel:              panel,
		Token:              token,
		GrantID:            newID,
		TokenEndpoint:      cfg.Endpoint.TokenURL,
		RevocationEndpoint: revokeEndpoint,
	}, signedIn, startID, errOut); err != nil {
		discard()
		return err
	}
	if err := s.initializeDefault(ctx); err != nil {
		return fmt.Errorf("login saved, but could not save default panel; use berth panel use <URL>: %w", err)
	}
	if before != nil && after != nil {
		reportChanges(errOut, before, after)
	}
	if after != nil && after.Email != "" {
		fmt.Fprintf(out, "Signed in to %s as %s\n", panel, after.Email)
		return nil
	}
	fmt.Fprintf(out, "Signed in to %s\n", panel)
	return nil
}

var errSignInChanged = errors.New("the sign-in for this panel changed in another terminal (another berth login, or a logout) while this one was open; this sign-in was discarded and the other kept; run berth login again if you still need it")

// sameSignIn reports whether old is still the sign-in this login set out to replace (startID,
// the grant saved when it started). Credentials saved before grant ids existed have none; they
// count as unchanged while still without one, since every login since stores its grant id.
func sameSignIn(startID string, old *credentials) bool {
	if old == nil {
		return false
	}
	return old.GrantID == startID
}

// switchCredentials saves next under the credential lock and revokes the sign-in it replaces,
// re-read here because a command may have rotated its refresh token during the flow. If another
// login (or a logout) changed the saved sign-in meanwhile, it saves nothing: the caller discards
// the new grant and the other one stays.
func switchCredentials(ctx context.Context, s store, panel string, h *http.Client, revokeEndpoint string, next *credentials, signedIn bool, startID string, errOut io.Writer) error {
	unlock, err := s.lock(ctx, panel)
	if err != nil {
		return err
	}
	defer unlock()
	var old *credentials
	if _, err := os.Stat(s.path(panel)); err == nil {
		if old, err = s.read(panel); err != nil {
			return err
		}
	}
	if signedIn != (old != nil) || signedIn && !sameSignIn(startID, old) {
		return errSignInChanged
	}
	if err := s.save(next); err != nil {
		return err
	}
	if old == nil {
		return nil
	}
	// The switch already happened: revoke even if the command was canceled or is at its deadline.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if revokeToken(cleanup, h, revokeEndpoint, old.Token) != nil {
		which := "the older entry for this device"
		if old.GrantID != "" {
			// Only an id saved with the revoked token is known to be its grant.
			which = "grant " + sanitize(old.GrantID) + ", the older entry for this device"
		}
		fmt.Fprintf(errOut, "The previous sign-in could not be revoked; revoke it in Account → Authorized clients on the panel (%s).\n", which)
	}
	return nil
}

// reportChanges says what the switch changed: the account, permissions no longer granted, and
// fewer organizations (a device sign-in covers one by default).
func reportChanges(errOut io.Writer, before, after *grantInfo) {
	if before.Email != "" && after.Email != "" && before.Email != after.Email {
		fmt.Fprintf(errOut, "Signed in as %s (was %s).\n", after.Email, before.Email)
	}
	var lost []string
	for _, sc := range before.Scopes {
		if !slices.Contains(after.Scopes, sc) {
			lost = append(lost, sc)
		}
	}
	if len(lost) > 0 {
		fmt.Fprintf(errOut, "No longer granted: %s. Run berth login --scopes %s and tick them to get them back.\n", strings.Join(lost, ", "), strings.Join(lost, ","))
	}
	if after.Orgs < before.Orgs {
		fmt.Fprintf(errOut, "This sign-in covers %d of the %d organizations the previous one did; choose Customize access on the sign-in page to add the others.\n", after.Orgs, before.Orgs)
	}
}
