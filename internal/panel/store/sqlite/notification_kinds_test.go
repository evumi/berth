package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Migration 0072 widens the kind check to the chat platform channels.
func TestNotificationChannelChatKinds(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "chat", 7201)
	now := time.Now().UTC()
	var in []store.NotificationChannel
	for i, k := range []string{"discord", "feishu", "dingtalk", "wecom"} {
		in = append(in, store.NotificationChannel{ID: "ntf_chat" + string(rune('a'+i)), Kind: k, SecretCipher: []byte{1}, SecretNonce: []byte{2},
			SecretLast4: "abcd", CreatedAt: now, UpdatedAt: now})
	}
	os := db.Org(g.org.ID)
	must(t, os.ReplaceNotificationChannels(ctx, in))
	l, err := os.NotificationChannels(ctx)
	must(t, err)
	if len(l) != 4 {
		t.Fatalf("channels = %+v", l)
	}
	if err := os.ReplaceNotificationChannels(ctx, []store.NotificationChannel{{ID: "ntf_bad", Kind: "pager", CreatedAt: now, UpdatedAt: now}}); err == nil {
		t.Fatal("unknown kind stored")
	}
}

// Migration 0079 adds the channel format: text by default, widget kept, anything else refused.
func TestNotificationChannelFormat(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "fmt", 7901)
	now := time.Now().UTC()
	os := db.Org(g.org.ID)
	must(t, os.ReplaceNotificationChannels(ctx, []store.NotificationChannel{
		{ID: "ntf_fmt_a", Kind: "telegram", Target: "42", CreatedAt: now, UpdatedAt: now},
		{ID: "ntf_fmt_b", Kind: "telegram", Target: "43", Format: "widget", CreatedAt: now, UpdatedAt: now},
	}))
	l, err := os.NotificationChannels(ctx)
	must(t, err)
	if len(l) != 2 || l[0].Format != "text" || l[1].Format != "widget" {
		t.Fatalf("channels = %+v", l)
	}
	if err := os.ReplaceNotificationChannels(ctx, []store.NotificationChannel{{ID: "ntf_fmt_c", Kind: "telegram", Format: "html", CreatedAt: now, UpdatedAt: now}}); err == nil {
		t.Fatal("unknown format stored")
	}
}

// Migration 0080: the message a channel sent for a subject, replaced on a newer send.
func TestNotificationMessages(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "msg", 8001)
	now := time.Now().UTC()
	os := db.Org(g.org.ID)
	must(t, os.ReplaceNotificationChannels(ctx, []store.NotificationChannel{{ID: "ntf_msg_a", Kind: "telegram", Target: "42", Format: "widget", CreatedAt: now, UpdatedAt: now}}))
	if _, err := os.NotificationMessage(ctx, "ntf_msg_a", "incident:inc_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	must(t, os.PutNotificationMessage(ctx, &store.NotificationMessage{ChannelID: "ntf_msg_a", Ref: "incident:inc_1", ChatID: "42", MessageID: 10}))
	must(t, os.PutNotificationMessage(ctx, &store.NotificationMessage{ChannelID: "ntf_msg_a", Ref: "incident:inc_1", ChatID: "42", MessageID: 11}))
	m, err := os.NotificationMessage(ctx, "ntf_msg_a", "incident:inc_1")
	must(t, err)
	if m.MessageID != 11 || m.ChatID != "42" {
		t.Fatalf("row = %+v", m)
	}
	// Saving the channel list again (same id) keeps the row; the channel must exist to write.
	must(t, os.ReplaceNotificationChannels(ctx, []store.NotificationChannel{{ID: "ntf_msg_a", Kind: "telegram", Target: "42", Format: "widget", CreatedAt: now, UpdatedAt: now}}))
	if _, err := os.NotificationMessage(ctx, "ntf_msg_a", "incident:inc_1"); err != nil {
		t.Fatalf("row lost on channel save: %v", err)
	}
	if err := os.PutNotificationMessage(ctx, &store.NotificationMessage{ChannelID: "ntf_gone", Ref: "x", ChatID: "42", MessageID: 1}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown channel: %v", err)
	}
	// Rows older than the TTL are invisible and pruned by the next write.
	if _, err := db.db.ExecContext(ctx, `UPDATE notification_messages SET updated_at = ? WHERE ref = 'incident:inc_1'`, ts(now.Add(-31*24*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := os.NotificationMessage(ctx, "ntf_msg_a", "incident:inc_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired row visible: %v", err)
	}
	must(t, os.PutNotificationMessage(ctx, &store.NotificationMessage{ChannelID: "ntf_msg_a", Ref: "incident:inc_2", ChatID: "42", MessageID: 12}))
	var n int
	if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_messages`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows after prune = %d %v", n, err)
	}
}
