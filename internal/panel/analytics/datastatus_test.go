package analytics

import (
	"testing"
	"time"
)

func TestDataStatusFromEvumiWindows(t *testing.T) {
	tests := []struct {
		name       string
		week, year float64
		fails      bool
		want       string
	}{
		{name: "visits in the last 7 days", week: 3, year: 3, want: dataStatusReceiving},
		{name: "visits only before the last 7 days", year: 9, want: dataStatusStale},
		{name: "no visits", want: dataStatusEmpty},
		{name: "evumi cannot be reached", fails: true, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.connectAndFinish(t, "example.com")
			e.evu.visitorsWeek, e.evu.visitorsYear, e.evu.overviewFails = tt.week, tt.year, tt.fails
			st := e.mustState(t, stateReq())
			if st.Status != statusReady || len(st.Sites) != 1 || st.Sites[0].DataStatus != tt.want {
				t.Fatalf("state = %+v", st)
			}
		})
	}
}

func TestDataStatusIsCachedForTTL(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	e.evu.visitorsWeek = 3
	now := testNow
	e.svc.cfg.Now = func() time.Time { return now }
	if st := e.mustState(t, stateReq()); st.Sites[0].DataStatus != dataStatusReceiving {
		t.Fatalf("first read = %+v", st.Sites)
	}
	e.evu.visitorsWeek = 0
	if st := e.mustState(t, stateReq()); st.Sites[0].DataStatus != dataStatusReceiving {
		t.Fatalf("read within the TTL = %+v, want the cached status", st.Sites)
	}
	now = testNow.Add(dataStatusTTL + time.Second)
	if st := e.mustState(t, stateReq()); st.Sites[0].DataStatus != dataStatusEmpty {
		t.Fatalf("read after the TTL = %+v", st.Sites)
	}
}

func TestDataStatusUnknownIsRetriedSoon(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	e.evu.overviewFails = true
	now := testNow
	e.svc.cfg.Now = func() time.Time { return now }
	if st := e.mustState(t, stateReq()); st.Sites[0].DataStatus != "" {
		t.Fatalf("failing read = %+v", st.Sites)
	}
	e.evu.overviewFails, e.evu.visitorsWeek = false, 3
	now = testNow.Add(dataStatusRetry + time.Second)
	if st := e.mustState(t, stateReq()); st.Sites[0].DataStatus != dataStatusReceiving {
		t.Fatalf("read after the retry interval = %+v, want a fresh probe", st.Sites)
	}
}
