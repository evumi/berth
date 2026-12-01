package backups

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

const backupKEKPurpose = "backup-kek"

// SetEncryptionPassphrase derives a new Org Backup KEK from passphrase via Argon2id, wraps it
// with the organization's DEK, and stores a new key version in org_backup_keys. Earlier key
// versions remain active so historical backups and PITR archives remain readable.
// The passphrase and derived KEK are cleared from memory before returning.
func (m *Manager) SetEncryptionPassphrase(ctx context.Context, orgID, by, passphrase string) (*store.OrgBackupKey, error) {
	if err := backupcrypto.ValidatePassphrase(passphrase); err != nil {
		return nil, &InputError{Field: "encryption_passphrase", Msg: err.Error()}
	}
	if latest, lerr := m.store.Org(orgID).LatestOrgBackupKey(ctx); lerr == nil && latest.KeyVersion >= math.MaxUint16 {
		return nil, &InputError{Field: "encryption_passphrase", Msg: "maximum backup encryption key version reached"}
	} else if lerr != nil && !errors.Is(lerr, core.ErrNotFound) {
		return nil, lerr
	}
	pass := []byte(passphrase)
	defer clear(pass)
	salt, err := backupcrypto.GenerateSalt()
	if err != nil {
		return nil, fmt.Errorf("generate backup key salt: %w", err)
	}
	params := backupcrypto.DefaultKDFParams()
	kek, err := backupcrypto.DeriveKEKContext(ctx, pass, salt, params)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &InputError{Field: "encryption_passphrase", Msg: err.Error()}
	}
	defer clear(kek)

	var stored store.OrgBackupKey
	now := m.cfg.Now().UTC()
	err = m.store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(orgID)
		nextVer := 1
		if latest, lerr := os.LatestOrgBackupKey(ctx); lerr == nil {
			nextVer = latest.KeyVersion + 1
		} else if !errors.Is(lerr, core.ErrNotFound) {
			return lerr
		}
		if nextVer > math.MaxUint16 {
			return &InputError{Field: "encryption_passphrase", Msg: "maximum backup encryption key version reached"}
		}
		cipher, nonce, _, serr := notify.Seal(ctx, m.box, orgID, backupKEKPurpose, "v"+strconv.Itoa(nextVer), kek)
		if serr != nil {
			return serr
		}
		k := &store.OrgBackupKey{
			KeyVersion: nextVer,
			Salt:       salt,
			KDFMemMiB:  int(params.MemMiB),
			KDFTime:    int(params.Time),
			KDFThreads: int(params.Threads),
			Cipher:     cipher,
			Nonce:      nonce,
			Active:     true,
			CreatedBy:  by,
			CreatedAt:  now,
		}
		if err := os.AddOrgBackupKey(ctx, k); err != nil {
			return err
		}
		stored = *k
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Never return sealed bytes to callers; metadata only.
	stored.Cipher, stored.Nonce = nil, nil
	return &stored, nil
}

// TargetView loads the organization's backup target together with its active encryption metadata.
func (m *Manager) TargetView(ctx context.Context, orgID string) (*View, error) {
	os := m.store.Org(orgID)
	t, err := os.BackupTarget(ctx)
	if err != nil {
		return nil, err
	}
	var key *store.OrgBackupKey
	if k, kerr := os.LatestOrgBackupKey(ctx); kerr == nil {
		key = k
	} else if !errors.Is(kerr, core.ErrNotFound) {
		return nil, kerr
	}
	v := ViewWithKey(t, key)
	return &v, nil
}

// ViewWithKey converts a stored target plus optional active backup encryption key into its API shape.
func ViewWithKey(t *store.BackupTarget, key *store.OrgBackupKey) View {
	v := ViewOf(t)
	if key != nil && key.Active {
		v.EncryptionEnabled = true
		v.EncryptionKeyVersion = key.KeyVersion
		ts := key.CreatedAt
		v.EncryptionKeyUpdatedAt = &ts
	}
	return v
}

// encryptionForService derives the latest per-service 32-byte encryption subkey for (orgID, serviceID).
// Returns (nil, nil) when the organization has not configured a backup encryption passphrase.
// Callers must clear the returned key via clearEnc once the gRPC call finishes.
func (m *Manager) encryptionForService(ctx context.Context, orgID, serviceID string) (*agentpb.BackupEncryption, error) {
	key, err := m.store.Org(orgID).LatestOrgBackupKey(ctx)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load org backup encryption key: %w", err)
	}
	return m.deriveServiceProtoKey(ctx, orgID, serviceID, key)
}

// decryptionKeyForVersion derives the per-service subkey for a specific historical key version.
// serviceID must always be the source service's ID (matching the AAD bound at encryption time).
func (m *Manager) decryptionKeyForVersion(ctx context.Context, orgID, serviceID string, keyVersion int) (*agentpb.BackupEncryption, error) {
	if keyVersion <= 0 {
		return nil, &InputError{Msg: "backup encryption key version is missing"}
	}
	keys, err := m.store.Org(orgID).OrgBackupKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("list org backup encryption keys: %w", err)
	}
	for i := range keys {
		if keys[i].KeyVersion == keyVersion && keys[i].Active {
			return m.deriveServiceProtoKey(ctx, orgID, serviceID, &keys[i])
		}
	}
	return nil, &InputError{Msg: fmt.Sprintf("backup encryption key version %d is not available for this organization", keyVersion)}
}

// allDecryptionKeysForService derives per-service subkeys for every active key version of the org,
// enabling PITR restores across base backups and WAL segments created before and after key rotation.
func (m *Manager) allDecryptionKeysForService(ctx context.Context, orgID, serviceID string) ([]*agentpb.BackupEncryption, error) {
	keys, err := m.store.Org(orgID).OrgBackupKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("list org backup encryption keys: %w", err)
	}
	out := make([]*agentpb.BackupEncryption, 0, len(keys))
	for i := range keys {
		if !keys[i].Active {
			continue
		}
		enc, err := m.deriveServiceProtoKey(ctx, orgID, serviceID, &keys[i])
		if err != nil {
			clearEncs(out)
			return nil, err
		}
		out = append(out, enc)
	}
	return out, nil
}

func (m *Manager) deriveServiceProtoKey(ctx context.Context, orgID, serviceID string, key *store.OrgBackupKey) (*agentpb.BackupEncryption, error) {
	kek, err := notify.Open(ctx, m.box, orgID, backupKEKPurpose, "v"+strconv.Itoa(key.KeyVersion), key.Cipher, key.Nonce)
	if err != nil {
		return nil, fmt.Errorf("unwrap backup encryption key v%d: %w", key.KeyVersion, err)
	}
	defer clear(kek)
	subkey, err := backupcrypto.DeriveServiceKey(kek, orgID, serviceID)
	if err != nil {
		return nil, fmt.Errorf("derive per-service backup key: %w", err)
	}
	return &agentpb.BackupEncryption{
		Key:        subkey,
		OrgSalt:    append([]byte(nil), key.Salt...),
		KdfMemMib:  uint32(key.KDFMemMiB),
		KdfTime:    uint32(key.KDFTime),
		KdfThreads: uint32(key.KDFThreads),
		KeyVersion: uint32(key.KeyVersion),
		OrgId:      orgID,
		ServiceId:  serviceID,
	}, nil
}

func clearEnc(enc *agentpb.BackupEncryption) {
	if enc != nil {
		clear(enc.Key)
		enc.Key = nil
	}
}

func clearEncs(encs []*agentpb.BackupEncryption) {
	for _, enc := range encs {
		clearEnc(enc)
	}
}

// ensure time import used by ViewWithKey
var _ time.Time
