package logbuf

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestHandlerCapturesAndForwards(t *testing.T) {
	var out bytes.Buffer
	buf := New(3)
	log := slog.New(NewHandler(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}), buf))

	log.Debug("hidden")
	log.Info("synced", "tracker", "deployments", "path", "/apis/apps/v1/deployments")
	log.With("tracker", "rbac").Warn("no permission to list resource", "err", "403 Forbidden")
	log.WithGroup("req").Error("boom", "id", 7)

	if !strings.Contains(out.String(), "synced") {
		t.Error("records must still reach the inner handler")
	}
	all := buf.Query(Filter{})
	if len(all) != 3 {
		t.Fatalf("debug must be filtered like the inner handler: %+v", all)
	}
	if all[1].Attrs["tracker"] != "rbac" || all[1].Level != "WARN" || all[2].Attrs["req.id"] != "7" {
		t.Errorf("attrs: %+v / %+v", all[1].Attrs, all[2].Attrs)
	}

	if got := buf.Query(Filter{MinLevel: slog.LevelWarn}); len(got) != 2 || got[0].Msg != "no permission to list resource" {
		t.Errorf("level filter: %+v", got)
	}
	if got := buf.Query(Filter{Attrs: map[string]string{"tracker": "deployments"}}); len(got) != 1 {
		t.Errorf("attr filter: %+v", got)
	}
	if got := buf.Query(Filter{Text: "FORBIDDEN"}); len(got) != 1 {
		t.Errorf("text filter: %+v", got)
	}

	// Ring eviction keeps the newest, returned oldest-first.
	log.Info("fourth")
	got := buf.Query(Filter{})
	if len(got) != 3 || got[0].Msg != "no permission to list resource" || got[2].Msg != "fourth" {
		t.Errorf("eviction/order: %v", msgs(got))
	}
	if got := buf.Query(Filter{Limit: 1}); len(got) != 1 || got[0].Msg != "fourth" {
		t.Errorf("limit keeps newest: %v", msgs(got))
	}
	last := got[len(got)-1].Seq
	log.Info("fifth")
	if got := buf.Query(Filter{AfterSeq: last}); len(got) != 1 || got[0].Msg != "fifth" {
		t.Errorf("after_seq: %v", msgs(got))
	}
	if got := buf.Query(Filter{Since: time.Now().Add(time.Hour)}); len(got) != 0 {
		t.Errorf("since: %v", msgs(got))
	}
	if c := buf.Counts(); c["INFO"]+c["WARN"]+c["ERROR"] != 3 {
		t.Errorf("counts: %v", c)
	}
	if s := got0(buf).String(); !strings.Contains(s, `err="403 Forbidden"`) && !strings.Contains(s, "fifth") {
		t.Errorf("string: %s", s)
	}
}

func got0(b *Buffer) Entry { return b.Query(Filter{Limit: 1})[0] }

func msgs(es []Entry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Msg)
	}
	return out
}
