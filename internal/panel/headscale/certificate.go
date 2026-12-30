package headscale

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Certificate puts a certificate the panel issued into Headscale's files and restarts it:
// Headscale reads them only when it starts. The files it replaces come back when the new ones
// are not served.
func (h *Helper) Certificate(ctx context.Context, in Input) error {
	return h.run(ctx, KindCertificate, in, func(o *op) error {
		if err := o.step("install"); err != nil {
			return err
		}
		l, err := o.ours(ctx, in)
		if err != nil {
			return err
		}
		o.remember(l)
		if l.cfg.TLSCert == "" || l.cfg.TLSKey == "" {
			return errors.New("this Headscale does not read its certificate from files")
		}
		certFile, single, _ := hostPath(l.spec, l.cfg.TLSCert)
		keyFile, singleKey, _ := hostPath(l.spec, l.cfg.TLSKey)
		if certFile == "" || keyFile == "" || single || singleKey {
			return errors.New("the certificate is mounted as single files, which cannot be replaced while the container keeps them")
		}
		renewed, err := checkPair([]byte(in.CertPEM), []byte(in.KeyPEM), l.ep.ServerName, o.Now())
		if err != nil {
			return err
		}
		if in.InstalledCert != "" {
			// The new one may be there already: installed by an operation whose end the panel missed.
			raw, err := readRegular(certFile)
			if err == nil {
				if leaf, err := parseLeaf(raw); err != nil || (certInfo(leaf).SHA256 != in.InstalledCert && !leaf.Equal(renewed)) {
					o.j.ErrorCode = "cert_overwritten"
					return fmt.Errorf("%s was changed by something else since Berth installed it; it was left alone. Stop what renews it there, then hand the certificate to Berth again", certFile)
				}
			}
		}
		if err := o.keepCertificate(certFile, keyFile); err != nil {
			return err
		}
		if err := o.phase(phaseStopped); err != nil {
			return err
		}
		for _, f := range []struct{ path, data string }{{keyFile, in.KeyPEM}, {certFile, in.CertPEM}} {
			st, err := os.Lstat(f.path)
			if err != nil {
				return err
			}
			uid, gid, ok := ownerOf(st)
			if !ok || os.Geteuid() != 0 {
				uid, gid = -1, -1
			}
			if err := writeFile(f.path, []byte(f.data), st.Mode().Perm(), uid, gid); err != nil {
				return err
			}
		}
		if err := o.step("restart"); err != nil {
			return err
		}
		if err := o.restart(ctx, l.c.ID, l.version); err != nil {
			return err
		}
		// Decided before the kept pair goes: without it there is no way back.
		if err := o.phase(phaseCommitted); err != nil {
			return err
		}
		o.dropCertificate()
		return nil
	})
}

func (o *op) certCopies() string { return filepath.Join(o.Dir, "certificate") }

func (o *op) keepCertificate(certFile, keyFile string) error {
	dir := o.certCopies()
	if strings.ContainsAny(certFile+keyFile, "\n") {
		return errors.New("the certificate's path holds a line break")
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	if err := copyFile(certFile, filepath.Join(dir, "tls.crt")); err != nil {
		return fmt.Errorf("keep the present certificate: %w", err)
	}
	if err := copyFile(keyFile, filepath.Join(dir, "tls.key")); err != nil {
		return fmt.Errorf("keep the present private key: %w", err)
	}
	return writeFile(filepath.Join(dir, "paths"), []byte(certFile+"\n"+keyFile+"\n"), 0o600, -1, -1)
}

// dropCertificate deletes the kept pair, its record first: while that exists, both files do.
func (o *op) dropCertificate() {
	_ = os.Remove(filepath.Join(o.certCopies(), "paths"))
	_ = os.RemoveAll(o.certCopies())
}

func (o *op) undoCertificate(ctx context.Context) error {
	dir := o.certCopies()
	raw, err := readRegular(filepath.Join(dir, "paths"))
	if os.IsNotExist(err) {
		return o.startAgain(ctx, "") // the pair was put back before the machine went down
	}
	if err != nil {
		return fmt.Errorf("the kept certificate: %w", err)
	}
	paths := strings.Split(string(raw), "\n")
	if len(paths) != 3 || !cleanAbs(paths[0]) || !cleanAbs(paths[1]) {
		return final(errors.New("the record of the kept certificate is unreadable"))
	}
	certFile, keyFile := paths[0], paths[1]
	for from, to := range map[string]string{filepath.Join(dir, "tls.key"): keyFile, filepath.Join(dir, "tls.crt"): certFile} {
		data, err := readRegular(from)
		if err != nil {
			return err
		}
		st, err := os.Lstat(from)
		if err != nil {
			return err
		}
		uid, gid, ok := ownerOf(st)
		if !ok || os.Geteuid() != 0 {
			uid, gid = -1, -1
		}
		if err := writeFile(to, data, st.Mode().Perm(), uid, gid); err != nil {
			return err
		}
	}
	if err := o.Docker.Stop(ctx, o.j.OldID); err != nil {
		return fmt.Errorf("stop Headscale: %w", err)
	}
	if err := o.startAgain(ctx, ""); err != nil {
		return err
	}
	o.dropCertificate()
	return nil
}
