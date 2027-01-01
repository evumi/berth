package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/api"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/sandboxes"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/sandboxtoken"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func newSandboxManager(
	db store.Store,
	box *secrets.Box,
	reg *agentsrv.Registry,
	sched *scheduler.Scheduler,
	router *routing.Refresher,
	dataDir, baseDomain, publicIP string,
	registryAddr func() string,
	allowPrivateS3 bool,
	log *slog.Logger,
) *sandboxes.Manager {
	sched.SetSandboxCaps(reg)
	var keyRing *sandboxtoken.KeyRing
	if dataDir != "" {
		kr, err := sandboxtoken.LoadKeyRing(filepath.Join(dataDir, "sandbox-keys"))
		if err != nil {
			log.Warn("load sandbox token key ring, falling back to ephemeral key", "err", err)
		} else {
			keyRing = kr
		}
	}
	return sandboxes.New(sandboxes.Config{
		Store:        db,
		Secrets:      box,
		Agents:       reg,
		Nodes:        sched,
		Quota:        sandboxQuotaAdapter{checker: quota.Checker{}},
		Routes:       router,
		Snapshots:    sandboxSnapshotS3Resolver{store: db, box: box, allowPrivate: allowPrivateS3, publicIP: publicIP},
		Audit:        sandboxAuditAdapter{store: db},
		BaseDomain:   baseDomain,
		PublicIP:     publicIP,
		KeyRing:      keyRing,
		RegistryAddr: registryAddr,
		ImageDigest:  sandboxes.GHCRImageDigest(&http.Client{Timeout: 10 * time.Second}),
		Log:          log,
	})
}

type sandboxQuotaAdapter struct {
	checker quota.Checker
}

func (a sandboxQuotaAdapter) CheckSandbox(ctx context.Context, os store.OrgStore, cpuMilli, memoryMB int) error {
	org, err := os.Get(ctx)
	if err != nil {
		return err
	}
	return a.checker.CheckSandbox(ctx, org, os, cpuMilli, memoryMB)
}

func (a sandboxQuotaAdapter) CheckSandboxStorage(ctx context.Context, os store.OrgStore, addStorageMB int64) error {
	org, err := os.Get(ctx)
	if err != nil {
		return err
	}
	return a.checker.CheckSandboxStorage(ctx, org, os, addStorageMB)
}

func (a sandboxQuotaAdapter) CheckSandboxPause(ctx context.Context, os store.OrgStore, addStorageMB int64) error {
	org, err := os.Get(ctx)
	if err != nil {
		return err
	}
	return a.checker.CheckSandboxPause(ctx, org, os, addStorageMB)
}

type sandboxAuditAdapter struct {
	store store.Store
}

func (a sandboxAuditAdapter) Record(ctx context.Context, orgID, actorID, action, target string, meta map[string]any) error {
	return audit.Record(ctx, a.store.Org(orgID), actorID, action, target, meta)
}

// sandboxSnapshotS3Resolver resolves an organization's S3 backup target and active backup
// encryption keys for P1b sandbox workspace snapshots.
type sandboxSnapshotS3Resolver struct {
	store        store.Store
	box          *secrets.Box
	allowPrivate bool
	publicIP     string
}

func (r sandboxSnapshotS3Resolver) DeleteSnapshotObject(ctx context.Context, orgID, objectKey string) error {
	if objectKey == "" {
		return nil
	}
	t, err := r.store.Org(orgID).BackupTarget(ctx)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load backup target: %w", err)
	}
	secBytes, err := notify.Open(ctx, r.box, orgID, "backup-target", "s3", t.SecretCipher, t.SecretNonce)
	if err != nil {
		return fmt.Errorf("open backup target secret: %w", err)
	}
	secret := string(secBytes)
	clear(secBytes)

	u, err := url.Parse(t.Endpoint)
	if err != nil || u.Host == "" {
		return errors.New("invalid backup target endpoint")
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if !r.allowPrivate {
		dialer.Control = (outbound.PublicGuard{LocalAddrs: hostAddrsWith(r.publicIP)}).Control
	}
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	defer tr.CloseIdleConnections()

	cli, err := minio.New(u.Host, &minio.Options{
		Creds:     credentials.NewStaticV4(t.AccessKey, secret, ""),
		Secure:    u.Scheme == "https",
		Region:    t.Region,
		Transport: tr,
	})
	if err != nil {
		return scrubS3Error(err, t.AccessKey, secret)
	}
	return scrubS3Error(cli.RemoveObject(ctx, t.Bucket, objectKey, minio.RemoveObjectOptions{}), t.AccessKey, secret)
}

func scrubS3Error(err error, accessKey, secretKey string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if secretKey != "" {
		msg = strings.ReplaceAll(msg, secretKey, "***")
		if esc := url.QueryEscape(secretKey); esc != secretKey {
			msg = strings.ReplaceAll(msg, esc, "***")
		}
	}
	if accessKey != "" {
		msg = strings.ReplaceAll(msg, accessKey, "***")
		if esc := url.QueryEscape(accessKey); esc != accessKey {
			msg = strings.ReplaceAll(msg, esc, "***")
		}
	}
	if msg != err.Error() {
		return errors.New(msg)
	}
	return err
}

func (r sandboxSnapshotS3Resolver) ResolveSnapshotS3(ctx context.Context, orgID, scopeID string) (*sandboxes.SnapshotS3Target, error) {
	os := r.store.Org(orgID)
	t, err := os.BackupTarget(ctx)
	if errors.Is(err, core.ErrNotFound) {
		return nil, &sandboxes.InputError{Message: "configure an organization S3 backup target first (PUT /orgs/{org}/backup-target)"}
	}
	if err != nil {
		return nil, fmt.Errorf("load backup target: %w", err)
	}
	secBytes, err := notify.Open(ctx, r.box, orgID, "backup-target", "s3", t.SecretCipher, t.SecretNonce)
	if err != nil {
		return nil, fmt.Errorf("open backup target secret: %w", err)
	}
	secret := string(secBytes)
	clear(secBytes)

	out := &sandboxes.SnapshotS3Target{
		Target: &agentpb.S3Target{
			Endpoint:  t.Endpoint,
			Region:    t.Region,
			Bucket:    t.Bucket,
			AccessKey: t.AccessKey,
			SecretKey: secret,
		},
		KeyPrefix: t.Prefix,
	}

	keys, err := os.OrgBackupKeys(ctx)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, fmt.Errorf("list org backup encryption keys: %w", err)
	}
	for i := range keys {
		if !keys[i].Active {
			continue
		}
		enc, err := r.deriveSnapshotKey(ctx, orgID, scopeID, &keys[i])
		if err != nil {
			return nil, err
		}
		out.DecryptionKeys = append(out.DecryptionKeys, enc)
		if out.Encryption == nil || keys[i].KeyVersion > int(out.Encryption.GetKeyVersion()) {
			out.Encryption = enc
		}
	}
	return out, nil
}

func (r sandboxSnapshotS3Resolver) deriveSnapshotKey(ctx context.Context, orgID, scopeID string, key *store.OrgBackupKey) (*agentpb.BackupEncryption, error) {
	kek, err := notify.Open(ctx, r.box, orgID, "backup-kek", "v"+strconv.Itoa(key.KeyVersion), key.Cipher, key.Nonce)
	if err != nil {
		return nil, fmt.Errorf("unwrap backup encryption key v%d: %w", key.KeyVersion, err)
	}
	defer clear(kek)
	subkey, err := backupcrypto.DeriveServiceKey(kek, orgID, scopeID)
	if err != nil {
		return nil, fmt.Errorf("derive sandbox snapshot key: %w", err)
	}
	return &agentpb.BackupEncryption{
		Key:        subkey,
		OrgSalt:    append([]byte(nil), key.Salt...),
		KdfMemMib:  uint32(key.KDFMemMiB),
		KdfTime:    uint32(key.KDFTime),
		KdfThreads: uint32(key.KDFThreads),
		KeyVersion: uint32(key.KeyVersion),
		OrgId:      orgID,
		ServiceId:  scopeID,
	}, nil
}

type nodeOfflineDrainer interface {
	DrainNode(ctx context.Context, nodeID string) (deploy.DrainReport, error)
	TakeNodeOffline(ctx context.Context, nodeID string) error
	BringNodeOnline(ctx context.Context, nodeID string) error
	NodeOfflineReport(nodeID string) (deploy.OfflineReport, bool)
	MigrateService(ctx context.Context, orgID, serviceID, envID, toNode, by string) (*core.ServiceMigration, error)
}

type sandboxNodeDrainer interface {
	DrainNode(ctx context.Context, nodeID string) error
}

// sandboxDrainer wraps deploy.Orchestrator so draining or taking a node offline also destroys
// active sandboxes on that node (sandboxes are ephemeral and never block node drain/offline).
type sandboxDrainer struct {
	inner     nodeOfflineDrainer
	sandboxes sandboxNodeDrainer
}

// The API finds optional abilities of Deps.NodeOffline by type assertion; a method this
// wrapper does not forward is a feature that answers 503. Service migration was one.
var (
	_ api.NodeDrainer        = sandboxDrainer{}
	_ api.NodeOfflineManager = sandboxDrainer{}
	_ interface {
		MigrateService(ctx context.Context, orgID, serviceID, envID, toNode, by string) (*core.ServiceMigration, error)
	} = sandboxDrainer{}
)

func (d sandboxDrainer) DrainNode(ctx context.Context, nodeID string) (deploy.DrainReport, error) {
	if d.sandboxes != nil {
		_ = d.sandboxes.DrainNode(ctx, nodeID)
	}
	return d.inner.DrainNode(ctx, nodeID)
}

func (d sandboxDrainer) TakeNodeOffline(ctx context.Context, nodeID string) error {
	if err := d.inner.TakeNodeOffline(ctx, nodeID); err != nil {
		return err
	}
	if d.sandboxes != nil {
		_ = d.sandboxes.DrainNode(ctx, nodeID)
	}
	return nil
}

func (d sandboxDrainer) BringNodeOnline(ctx context.Context, nodeID string) error {
	return d.inner.BringNodeOnline(ctx, nodeID)
}

func (d sandboxDrainer) NodeOfflineReport(nodeID string) (deploy.OfflineReport, bool) {
	return d.inner.NodeOfflineReport(nodeID)
}

// MigrateService moves one service with volumes to another node. Sandboxes are untouched: the
// node stays in service.
func (d sandboxDrainer) MigrateService(ctx context.Context, orgID, serviceID, envID, toNode, by string) (*core.ServiceMigration, error) {
	return d.inner.MigrateService(ctx, orgID, serviceID, envID, toNode, by)
}
