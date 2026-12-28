package dbbrowse

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/jackc/pgx/v5/pgproto3"
)

func TestPerContainerReadWriteConcurrencySlots(t *testing.T) {
	r := &Runner{}
	var releases []func()
	for i := range maxConcurrentReads {
		rel, ok := r.acquireSlot("ctr-1", false)
		if !ok {
			t.Fatalf("read slot %d unexpectedly denied", i)
		}
		releases = append(releases, rel)
	}
	// 5th concurrent read on same container is rejected.
	if _, ok := r.acquireSlot("ctr-1", false); ok {
		t.Fatal("exceeded maxConcurrentReads")
	}
	// Exclusive write is rejected while reads are active.
	if _, ok := r.acquireSlot("ctr-1", true); ok {
		t.Fatal("write acquired while reads active")
	}
	// Other container is unaffected.
	relOther, ok := r.acquireSlot("ctr-2", true)
	if !ok {
		t.Fatal("independent container blocked")
	}
	relOther()

	for _, rel := range releases {
		rel()
	}

	// Write acquires exclusive access and blocks both reads and writes.
	relW, ok := r.acquireSlot("ctr-1", true)
	if !ok {
		t.Fatal("write failed after reads drained")
	}
	if _, ok := r.acquireSlot("ctr-1", false); ok {
		t.Fatal("read acquired during write")
	}
	if _, ok := r.acquireSlot("ctr-1", true); ok {
		t.Fatal("second write acquired during write")
	}
	relW()

	// After write releases, reads succeed again.
	relR, ok := r.acquireSlot("ctr-1", false)
	if !ok {
		t.Fatal("read failed after write released")
	}
	relR()
}

func TestNativePostgresBrowseAndPoolReuse(t *testing.T) {
	calls := 0
	addr, done := postgresQueryPeer(t, func(peer *pgproto3.Backend, step int, sql string) bool {
		calls++
		switch step % 3 {
		case 0:
			postgresCommand(peer, "BEGIN", 'T')
		case 1:
			peer.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
				{Name: []byte("schema"), DataTypeOID: 25},
				{Name: []byte("name"), DataTypeOID: 25},
			}})
			peer.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("public"), []byte("users")}})
			peer.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			peer.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
		case 2:
			postgresCommand(peer, "ROLLBACK", 'I')
		}
		return peer.Flush() == nil
	})
	r := &Runner{}
	defer r.Close()
	env := map[string]string{"POSTGRES_USER": "managed-user", "POSTGRES_DB": "managed-db"}
	// Run two sequential browses against the single-accept postgresQueryPeer: the second
	// MUST reuse the pooled read connection instead of dialing a second TCP connection!
	for i := range 2 {
		res, err := r.browsePostgresNative(context.Background(), &agentpb.DatabaseBrowse{Kind: "postgres"}, addr, env)
		if err != nil {
			t.Fatalf("browse %d: %v", i, err)
		}
		if len(res.Columns) != 2 || len(res.Rows) != 1 || res.Rows[0][1] != "users" {
			t.Fatalf("browse %d unexpected result: %+v", i, res)
		}
	}
	r.Close()
	stmts := <-done
	if len(stmts) != 6 {
		t.Fatalf("expected 6 statements (2 pooled browses on 1 TCP conn), got %d: %v", len(stmts), stmts)
	}
}

func TestJSONRowEncodedLenMatchesMarshal(t *testing.T) {
	strp := func(s string) *string { return &s }
	cases := [][]*string{
		{},
		{nil},
		{strp(""), nil, strp("hello")},
		{strp("<script>&\"'\\\n\r\t\b\f\x00\x1f\u2028\u2029中文")},
		{strp(string([]byte{0xff, 0xfe, 'a', 0x80}))},
		{strp(strings.Repeat("x<&>", 50)), nil, strp("ok")},
	}
	for i, row := range cases {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if got := jsonRowEncodedLen(row); got != len(raw) {
			t.Fatalf("case %d: jsonRowEncodedLen=%d != len(json.Marshal)=%d (%s)", i, got, len(raw), string(raw))
		}
	}
	_ = http.StatusOK
}
