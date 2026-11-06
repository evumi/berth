package sqlite

import (
	"context"
	"testing"
	"time"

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
