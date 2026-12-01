package api

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// RegistrySecrets seals passwords with the org and credential ID in the authenticated data.
// The CRUD API never needs to decrypt a saved password.
type RegistrySecrets interface {
	SealOrgSecret(context.Context, string, string, string, []byte) ([]byte, []byte, error)
}

const registryCredentialPurpose = "registry-credential"
const registryCredentialBodyLimit = 64 << 10

type registryCredentialRequest struct {
	Name     string  `json:"name"`
	Server   string  `json:"server"`
	Username string  `json:"username"`
	Password *string `json:"password"`
}

func decodeRegistryCredential(w http.ResponseWriter, r *http.Request, create bool) (*registryCredentialRequest, error) {
	if err := requireJSON(r); err != nil {
		return nil, err
	}
	// Read the complete bounded body so trailing JSON and oversized whitespace are rejected too.
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, registryCredentialBodyLimit))
	if err != nil {
		return nil, err
	}
	var req registryCredentialRequest
	if err := json.Unmarshal(b, &req); err != nil {
		return nil, invalid("", "malformed JSON body")
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Server = strings.ToLower(strings.TrimSpace(req.Server))
	req.Username = strings.TrimSpace(req.Username)
	for _, f := range []struct {
		name, value string
		max         int
	}{{"name", req.Name, 64}, {"username", req.Username, 256}} {
		if f.value == "" || utf8.RuneCountInString(f.value) > f.max || strings.ContainsFunc(f.value, unicode.IsControl) {
			return nil, invalid(f.name, f.name+" must be 1 to "+strconv.Itoa(f.max)+" characters without control characters")
		}
	}
	if !validRegistryServer(req.Server) {
		return nil, invalid("server", "server must be a registry host with an optional port, without a scheme, path or userinfo")
	}
	if create && req.Password == nil {
		return nil, invalid("password", "password is required")
	}
	if req.Password != nil && (len(*req.Password) == 0 || len(*req.Password) > 16<<10) {
		return nil, invalid("password", "password must be 1 to 16384 bytes")
	}
	return &req, nil
}

func validRegistryServer(server string) bool {
	if server == "" || len(server) > 259 || strings.ContainsAny(server, "/\\@?#%") || strings.ContainsFunc(server, unicode.IsSpace) {
		return false
	}
	// Docker reads "acme/app" as Docker Hub's acme namespace, so a single-label host never
	// names a registry an image can reach (core.ImageRegistryHost).
	if !strings.ContainsAny(server, ".:") && server != "localhost" {
		return false
	}
	host := server
	if strings.Contains(server, ":") {
		if strings.HasPrefix(server, "[") && strings.HasSuffix(server, "]") {
			return net.ParseIP(server[1:len(server)-1]) != nil
		}
		var port string
		var err error
		host, port, err = net.SplitHostPort(server)
		if err != nil || port == "" {
			return false
		}
		for _, c := range port {
			if c < '0' || c > '9' {
				return false
			}
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	if net.ParseIP(host) != nil {
		return true
	}
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func (s *server) listRegistryCredentials(w http.ResponseWriter, r *http.Request) {
	cs, err := s.org(r).RegistryCredentials(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if cs == nil {
		cs = []core.RegistryCredential{}
	}
	writeJSON(w, http.StatusOK, items(cs))
}

func (s *server) getRegistryCredential(w http.ResponseWriter, r *http.Request) {
	c, err := s.org(r).RegistryCredential(r.Context(), chi.URLParam(r, "credential"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *server) sealRegistryPassword(r *http.Request, orgID, id, password string) (*store.SealedSecret, error) {
	box, ok := s.d.Secrets.(RegistrySecrets)
	if !ok {
		return nil, unavailable("registry credential encryption")
	}
	cipher, nonce, err := box.SealOrgSecret(r.Context(), orgID, registryCredentialPurpose, id, []byte(password))
	if err != nil {
		return nil, err
	}
	return &store.SealedSecret{Cipher: cipher, Nonce: nonce}, nil
}

func (s *server) createRegistryCredential(w http.ResponseWriter, r *http.Request) {
	req, err := decodeRegistryCredential(w, r, true)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	c := &core.RegistryCredential{ID: ids.New("rcr"), Name: req.Name, Server: req.Server, Username: req.Username,
		CreatedBy: s.user(r).ID, CreatedAt: s.now(), Last4: secrets.Last4(*req.Password)}
	sealed, err := s.sealRegistryPassword(r, os.OrgID(), c.ID, *req.Password)
	if err == nil {
		err = os.CreateRegistryCredential(r.Context(), c, *sealed)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "registry_credential.create", "registry_credential:"+c.ID, nil)
	writeJSON(w, http.StatusCreated, c)
}

func (s *server) updateRegistryCredential(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	// Resolve ownership before accepting a password or attempting encryption.
	c, err := os.RegistryCredential(r.Context(), chi.URLParam(r, "credential"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	req, err := decodeRegistryCredential(w, r, false)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Password == nil && !strings.EqualFold(req.Server, c.Server) {
		s.writeError(w, r, invalid("password", "re-enter the password when changing the registry server"))
		return
	}
	c.Name, c.Server, c.Username = req.Name, req.Server, req.Username
	var sealed *store.SealedSecret
	if req.Password != nil {
		sealed, err = s.sealRegistryPassword(r, os.OrgID(), c.ID, *req.Password)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		c.Last4 = secrets.Last4(*req.Password)
	}
	if err := os.UpdateRegistryCredential(r.Context(), c, sealed); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "registry_credential.update", "registry_credential:"+c.ID, nil)
	writeJSON(w, http.StatusOK, c)
}

func (s *server) deleteRegistryCredential(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	c, err := os.RegistryCredential(r.Context(), chi.URLParam(r, "credential"))
	if err == nil {
		err = os.DeleteRegistryCredential(r.Context(), c.ID)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "registry_credential.delete", "registry_credential:"+c.ID, nil)
	noContent(w)
}
