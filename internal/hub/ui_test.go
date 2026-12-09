package hub

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"energon/internal/api"
)

// A locked or empty machine reports the worker's 24 h "away" value; show it
// as away, not as "idle 24h00m".
func TestWorkerCardIdle(t *testing.T) {
	u, err := NewUI()
	if err != nil {
		t.Fatal(err)
	}
	card := func(idle int64) string {
		w := workerView{Worker: Worker{Name: "w", LastSeen: time.Now(), Info: api.Heartbeat{IdleSec: idle, Reason: "screen locked"}}, Online: true, State: api.WorkerIdle}
		rec := httptest.NewRecorder()
		u.render(rec, "workers-cards", map[string]any{"Workers": []workerView{w}})
		return rec.Body.String()
	}
	if c := card(86400); !strings.Contains(c, "<dd>away</dd>") {
		t.Fatalf("24 h idle not shown as away:\n%s", c)
	}
	if c := card(90); strings.Contains(c, "<dd>away</dd>") {
		t.Fatalf("90 s idle shown as away:\n%s", c)
	}
}
