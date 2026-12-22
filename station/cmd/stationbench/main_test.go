package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSummaryRetainsFailures(t *testing.T) {
	rows := summarize([]sample{{OK: false}, {OK: true, TotalMS: 3}, {OK: true, TotalMS: 1}, {OK: false}})
	if len(rows) != 1 || rows[0].N != 2 || rows[0].Median != 2 || rows[0].FailureRate != .5 {
		t.Fatalf("unexpected summary: %#v", rows)
	}
}

func TestRejectMissingResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer server.Close()
	c := daemonClient{base: server.URL, http: server.Client()}
	if err := c.do(context.Background(), "POST", "/container/run", nil, &runResp{}); err == nil {
		t.Fatal("empty run response accepted")
	}
}

func TestApplyLimits(t *testing.T) {
	req := map[string]any{}
	limits{memory: "512m", cpus: 0.25, pids: 64}.apply(req)
	if req["memory"] != "512m" || req["cpus"] != "0.25" || req["pids_limit"] != 64 {
		t.Fatalf("%v", req)
	}
}
