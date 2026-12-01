package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

// TestChatApprovalPartialRetainsButtonsUntilComplete verifies that Telegram, Slack, and Feishu
// keep interactive Approve/Reject controls intact after a partial approval (e.g. 1/2) and remove
// them only once the release decision completes (final approval or rejection).
func TestChatApprovalPartialRetainsButtonsUntilComplete(t *testing.T) {
	rw := newReleaseWorld(t)
	o := rw.o
	ctx := context.Background()

	var tgMu sync.Mutex
	var tgEdits []map[string]any
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/editMessageText") {
			var body map[string]any
			_ = json.Unmarshal(b, &body)
			tgMu.Lock()
			tgEdits = append(tgEdits, body)
			tgMu.Unlock()
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":42}}`))
	}))
	defer tgSrv.Close()

	n := notify.New(notify.Config{TelegramAPI: tgSrv.URL, AllowPrivate: true}, rw.h.db, rw.h.box)
	n.PanelURL = func() string { return "https://berth.example.com" }
	rw.h.s.d.P2.Notify = n

	var slackMu sync.Mutex
	var slackBodies []map[string]any
	rw.h.s.chatSlackHTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		slackMu.Lock()
		slackBodies = append(slackBodies, m)
		slackMu.Unlock()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: make(http.Header)}, nil
	})}

	// Two distinct approvers (QA and Owner); deployments are created by rw.member2I.
	qaUser := rw.h.createUser("qa_multi@example.com", "qa multi pass")
	rw.w.owner.must(201, "POST", o+"/members", map[string]any{"email": qaUser.Email, "role": "qa"}, nil)

	rw.put(t, rw.w.project, map[string]any{
		"deployer_roles":       []string{"owner", "eng"},
		"approver_roles":       []string{"owner", "qa"},
		"required_approvals":   2,
		"forbid_self_approval": true,
	})

	tgSecret := "tg_multi_secret_123456"
	slackSecret := "slack_multi_secret_123456"
	feishuSecret := "feishu_multi_secret_123456"
	var notifResp struct {
		Items []notify.ChannelView `json:"items"`
	}
	rw.w.owner.must(200, "PUT", o+"/notifications", map[string]any{
		"language": "en",
		"items": []map[string]any{
			{"kind": "telegram", "target": "888001", "bot_token": "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ", "signing_secret": tgSecret},
			{"kind": "slack", "url": "https://hooks.slack.com/services/T1/B2/secret4444", "signing_secret": slackSecret},
			{"kind": "feishu", "url": "https://open.feishu.cn/open-apis/bot/v2/hook/feishutoken888888", "signing_secret": feishuSecret},
		},
	}, &notifResp)
	var tgID, slackID, feishuID string
	for _, ch := range notifResp.Items {
		switch ch.Kind {
		case "telegram":
			tgID = ch.ID
		case "slack":
			slackID = ch.ID
		case "feishu":
			feishuID = ch.ID
		}
	}

	// Bind both approvers across all 3 providers.
	now := time.Now().UTC()
	ownerID := rw.ownerID
	for _, ci := range []store.ChatIdentity{
		{UserID: qaUser.ID, Provider: "telegram", ExternalUserID: "1001", DisplayName: "qa_tg", CreatedAt: now},
		{UserID: ownerID, Provider: "telegram", ExternalUserID: "1002", DisplayName: "owner_tg", CreatedAt: now},
		{UserID: qaUser.ID, Provider: "slack", WorkspaceID: "T_M1", ExternalUserID: "U_QA_1", DisplayName: "qa_slack", CreatedAt: now},
		{UserID: ownerID, Provider: "slack", WorkspaceID: "T_M1", ExternalUserID: "U_OWN_2", DisplayName: "owner_slack", CreatedAt: now},
		{UserID: qaUser.ID, Provider: "feishu", WorkspaceID: "TK_M1", ExternalUserID: "ou_qa_1", DisplayName: "qa_feishu", CreatedAt: now},
		{UserID: ownerID, Provider: "feishu", WorkspaceID: "TK_M1", ExternalUserID: "ou_own_2", DisplayName: "owner_feishu", CreatedAt: now},
	} {
		c := ci
		must(t, rw.h.db.System().PutChatIdentity(ctx, &c))
	}

	postRaw := func(path string, headers map[string]string, body []byte) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest("POST", rw.h.srv.URL+"/api/v1"+path, bytes.NewReader(body))
		must(t, err)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		must(t, err)
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}
	signSlack := func(raw []byte, ct string) map[string]string {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		m := hmac.New(sha256.New, []byte(slackSecret))
		m.Write([]byte("v0:" + ts + ":"))
		m.Write(raw)
		return map[string]string{
			"Content-Type":              ct,
			"X-Slack-Request-Timestamp": ts,
			"X-Slack-Signature":         "v0=" + hex.EncodeToString(m.Sum(nil)),
		}
	}
	signFeishu := func(raw []byte, nonce string) map[string]string {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sum := sha256.New()
		sum.Write([]byte(ts))
		sum.Write([]byte(nonce))
		sum.Write([]byte(feishuSecret))
		sum.Write(raw)
		return map[string]string{
			"Content-Type":             "application/json",
			"X-Lark-Request-Timestamp": ts,
			"X-Lark-Request-Nonce":     nonce,
			"X-Lark-Signature":         hex.EncodeToString(sum.Sum(nil)),
		}
	}

	tgPath := fmt.Sprintf("/notify-interactions/telegram/%s/%s", rw.w.orgA, tgID)
	slackPath := fmt.Sprintf("/notify-interactions/slack/%s/%s", rw.w.orgA, slackID)
	feishuPath := fmt.Sprintf("/notify-interactions/feishu/%s/%s", rw.w.orgA, feishuID)

	t.Run("telegram retains inline keyboard on 1/2 approval and clears on 2/2 and rejection", func(t *testing.T) {
		depID := rw.held(t, rw.w.svc, rw.member2I)
		sendCB := func(updID int64, cbID string, fromID int64, action, dep, origText string) {
			t.Helper()
			raw, _ := json.Marshal(map[string]any{
				"update_id": updID,
				"callback_query": map[string]any{
					"id":   cbID,
					"from": map[string]any{"id": fromID},
					"data": "berth:" + action + ":" + dep,
					"message": map[string]any{
						"message_id": 42,
						"text":       origText,
						"chat":       map[string]any{"id": 888001},
					},
				},
			})
			code, body := postRaw(tgPath, map[string]string{"X-Telegram-Bot-Api-Secret-Token": tgSecret}, raw)
			if code != 200 {
				t.Fatalf("telegram cb status=%d body=%s", code, body)
			}
		}

		// 1st approval (1/2): deployment stays awaiting_approval, inline keyboard MUST stay intact.
		sendCB(101, "cb_tg_1", 1001, "approve", depID, "Release pending approval")
		var depCheck struct{ Deployment core.Deployment }
		rw.w.owner.must(200, "GET", o+"/deployments/"+depID, nil, &depCheck)
		if !depCheck.Deployment.AwaitingApproval {
			t.Fatalf("expected deployment to remain awaiting_approval after 1/2 approval")
		}
		tgMu.Lock()
		if len(tgEdits) != 1 {
			tgMu.Unlock()
			t.Fatalf("expected 1 editMessageText call, got %d", len(tgEdits))
		}
		edit1 := tgEdits[0]
		tgMu.Unlock()
		text1, _ := edit1["text"].(string)
		if !strings.Contains(text1, "1/2 approved") {
			t.Fatalf("expected partial approval progress in Telegram text, got %q", text1)
		}
		rm1, _ := edit1["reply_markup"].(map[string]any)
		kb1, _ := rm1["inline_keyboard"].([]any)
		if len(kb1) == 0 {
			t.Fatalf("expected Telegram inline_keyboard to be retained on partial approval, got %+v", edit1["reply_markup"])
		}
		kb1JSON, _ := json.Marshal(kb1)
		if !strings.Contains(string(kb1JSON), "berth:approve:"+depID) || !strings.Contains(string(kb1JSON), "berth:reject:"+depID) {
			t.Fatalf("expected approve & reject buttons in retained Telegram keyboard, got %s", kb1JSON)
		}

		// 2nd approval (2/2): deployment is released, inline keyboard MUST be cleared.
		sendCB(102, "cb_tg_2", 1002, "approve", depID, text1)
		var depCheck2 struct{ Deployment core.Deployment }
		rw.w.owner.must(200, "GET", o+"/deployments/"+depID, nil, &depCheck2)
		if depCheck2.Deployment.AwaitingApproval {
			t.Fatalf("expected deployment to be released after 2/2 approval")
		}
		tgMu.Lock()
		if len(tgEdits) != 2 {
			tgMu.Unlock()
			t.Fatalf("expected 2 editMessageText calls, got %d", len(tgEdits))
		}
		edit2 := tgEdits[1]
		tgMu.Unlock()
		text2, _ := edit2["text"].(string)
		if !strings.Contains(text2, "2/2 approved") {
			t.Fatalf("expected 2/2 progress in final Telegram text, got %q", text2)
		}
		rm2, _ := edit2["reply_markup"].(map[string]any)
		kb2, _ := rm2["inline_keyboard"].([]any)
		if len(kb2) != 0 {
			t.Fatalf("expected empty Telegram inline_keyboard on final approval, got %+v", rm2)
		}

		// Partial approval followed by rejection clears keyboard on reject.
		depID2 := rw.held(t, rw.w.svc, rw.member2I)
		sendCB(103, "cb_tg_3", 1001, "approve", depID2, "Release #2")
		sendCB(104, "cb_tg_4", 1002, "reject", depID2, "Release #2")
		tgMu.Lock()
		editReject := tgEdits[len(tgEdits)-1]
		tgMu.Unlock()
		rmR, _ := editReject["reply_markup"].(map[string]any)
		kbR, _ := rmR["inline_keyboard"].([]any)
		if len(kbR) != 0 {
			t.Fatalf("expected empty Telegram inline_keyboard after rejection, got %+v", rmR)
		}
	})

	t.Run("slack retains actions block on 1/2 approval and removes on 2/2 approval", func(t *testing.T) {
		depID := rw.held(t, rw.w.svc, rw.member2I)
		hasActionsBlock := func(msg map[string]any) bool {
			blocks, _ := msg["blocks"].([]any)
			for _, rawB := range blocks {
				b, _ := rawB.(map[string]any)
				if b["type"] == "actions" {
					jb, _ := json.Marshal(b)
					if strings.Contains(string(jb), "berth_approve") && strings.Contains(string(jb), "berth_reject") && strings.Contains(string(jb), depID) {
						return true
					}
				}
			}
			return false
		}
		sendSlack := func(userID, actionID, origText, respURL string) map[string]any {
			t.Helper()
			p, _ := json.Marshal(map[string]any{
				"type":         "block_actions",
				"team":         map[string]any{"id": "T_M1"},
				"user":         map[string]any{"id": userID},
				"response_url": respURL,
				"message":      map[string]any{"text": origText},
				"actions":      []map[string]any{{"action_id": actionID, "value": depID}},
			})
			form := []byte(url.Values{"payload": {string(p)}}.Encode())
			code, body := postRaw(slackPath, signSlack(form, "application/x-www-form-urlencoded"), form)
			if code != 200 {
				t.Fatalf("slack action status=%d body=%s", code, body)
			}
			if respURL != "" {
				rw.h.s.chatSlackWG.Wait()
				slackMu.Lock()
				defer slackMu.Unlock()
				return slackBodies[len(slackBodies)-1]
			}
			var out map[string]any
			must(t, json.Unmarshal(body, &out))
			return out
		}

		// 1st approval via response_url: actions block MUST remain intact!
		msg1 := sendSlack("U_QA_1", "berth_approve", "Release pending approval", "https://hooks.slack.com/actions/T_M1/1/partial")
		if msg1["replace_original"] != true {
			t.Fatalf("expected replace_original=true on Slack partial approval: %+v", msg1)
		}
		if text1, _ := msg1["text"].(string); !strings.Contains(text1, "1/2 approved") {
			t.Fatalf("expected 1/2 approved in Slack card text, got %q", text1)
		}
		if !hasActionsBlock(msg1) {
			t.Fatalf("expected Slack actions block with Approve/Reject retained on partial approval, got %+v", msg1["blocks"])
		}

		// 2nd approval via response_url: actions block MUST be removed!
		msg2 := sendSlack("U_OWN_2", "berth_approve", msg1["text"].(string), "https://hooks.slack.com/actions/T_M1/2/final")
		if text2, _ := msg2["text"].(string); !strings.Contains(text2, "2/2 approved") {
			t.Fatalf("expected 2/2 approved in final Slack card text, got %q", text2)
		}
		if hasActionsBlock(msg2) {
			t.Fatalf("expected Slack actions block to be removed on final approval, got %+v", msg2["blocks"])
		}
	})

	t.Run("feishu retains card action buttons on 1/2 approval and removes on 2/2 approval", func(t *testing.T) {
		depID := rw.held(t, rw.w.svc, rw.member2I)
		hasActionElement := func(resp map[string]any) bool {
			card, _ := resp["card"].(map[string]any)
			elems, _ := card["elements"].([]any)
			for _, rawE := range elems {
				el, _ := rawE.(map[string]any)
				if el["tag"] == "action" {
					je, _ := json.Marshal(el)
					if strings.Contains(string(je), `"approve"`) && strings.Contains(string(je), `"reject"`) && strings.Contains(string(je), depID) {
						return true
					}
				}
			}
			return false
		}
		sendFeishu := func(openID, action, nonce string) map[string]any {
			t.Helper()
			raw, _ := json.Marshal(map[string]any{
				"tenant_key": "TK_M1",
				"open_id":    openID,
				"action": map[string]any{
					"value": map[string]string{
						"action":        action,
						"deployment_id": depID,
					},
				},
			})
			code, body := postRaw(feishuPath, signFeishu(raw, nonce), raw)
			if code != 200 {
				t.Fatalf("feishu action status=%d body=%s", code, body)
			}
			var out map[string]any
			must(t, json.Unmarshal(body, &out))
			return out
		}

		// 1st approval (1/2): card header orange + action buttons retained!
		resp1 := sendFeishu("ou_qa_1", "approve", "nonce_f_partial_1")
		card1, _ := resp1["card"].(map[string]any)
		hdr1, _ := card1["header"].(map[string]any)
		if hdr1["template"] != "orange" {
			t.Fatalf("expected orange card header on partial approval, got %+v", hdr1)
		}
		raw1, _ := json.Marshal(card1)
		if !strings.Contains(string(raw1), "1/2 approved") {
			t.Fatalf("expected 1/2 approved in Feishu card body, got %s", raw1)
		}
		if !hasActionElement(resp1) {
			t.Fatalf("expected Feishu card action element retained on partial approval, got %s", raw1)
		}

		// 2nd approval (2/2): card header green + action buttons removed!
		resp2 := sendFeishu("ou_own_2", "approve", "nonce_f_final_2")
		card2, _ := resp2["card"].(map[string]any)
		hdr2, _ := card2["header"].(map[string]any)
		if hdr2["template"] != "green" {
			t.Fatalf("expected green card header on final approval, got %+v", hdr2)
		}
		raw2, _ := json.Marshal(card2)
		if !strings.Contains(string(raw2), "2/2 approved") {
			t.Fatalf("expected 2/2 approved in final Feishu card body, got %s", raw2)
		}
		if hasActionElement(resp2) {
			t.Fatalf("expected Feishu card action buttons removed on final approval, got %s", raw2)
		}
	})
}
