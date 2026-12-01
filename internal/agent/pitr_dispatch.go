package agent

import (
	"context"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

// pitrCommand runs one of the point-in-time recovery commands. Storage and database
// credentials arrive in the message; every error is redacted with them before it goes back.
func (d *dispatcher) pitrCommand(ctx context.Context, msg *agentpb.PanelMessage) *agentpb.CommandResult {
	if d.pitr == nil {
		return &agentpb.CommandResult{Error: "point-in-time recovery is not available on this node"}
	}
	switch c := msg.GetCmd().(type) {
	case *agentpb.PanelMessage_PitrArchive:
		req := c.PitrArchive
		defer clearBackupEnc(req.GetEncryption())
		red := pitrRedactor(req.GetDbEnv(), req.GetTarget())
		st, err := d.pitr.Archive(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrArchive{PitrArchive: st}}
	case *agentpb.PanelMessage_PitrBaseBackup:
		req := c.PitrBaseBackup
		defer clearBackupEnc(req.GetEncryption())
		red := pitrRedactor(req.GetDbEnv(), req.GetTarget())
		res, err := d.pitr.BaseBackup(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrBase{PitrBase: res}}
	case *agentpb.PanelMessage_PitrRestorePrepare:
		req := c.PitrRestorePrepare
		defer func() {
			clearBackupEnc(req.GetEncryption())
			for _, dk := range req.GetDecryptionKeys() {
				clearBackupEnc(dk)
			}
		}()
		red := pitrRedactor(nil, req.GetTarget())
		res, err := d.pitr.RestorePrepare(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrRestore{PitrRestore: res}}
	case *agentpb.PanelMessage_PitrRestoreFinish:
		req := c.PitrRestoreFinish
		red := pitrRedactor(req.GetDbEnv(), nil)
		res, err := d.pitr.RestoreFinish(ctx, req)
		if err != nil {
			return fail(err, red)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrRestore{PitrRestore: res}}
	}
	return &agentpb.CommandResult{Error: "unknown command"}
}

func clearBackupEnc(e *agentpb.BackupEncryption) {
	if e != nil && len(e.Key) > 0 {
		clear(e.Key)
		e.Key = nil
	}
}

func pitrRedactor(env map[string]string, t *agentpb.S3Target) *redact.Redactor {
	var vals []string
	for _, v := range env {
		vals = append(vals, v)
	}
	if t != nil {
		vals = append(vals, t.GetSecretKey())
	}
	return redact.New(vals)
}
