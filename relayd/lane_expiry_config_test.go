package main

import (
	"fmt"
	"testing"
	"time"
)

func TestAppConfigSetsLaneExpiry(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1"})
	if err := s.saveAppState(&AppState{App: "demo", Env: EnvPreview, Branch: "fix", Engine: EngineDocker, Stopped: true}); err != nil {
		t.Fatal(err)
	}
	post := func(env, branch string, at int64) int {
		return postLane(s.handleAppConfig, fmt.Sprintf(`{"app":"demo","env":%q,"branch":%q,"expires_at":%d}`, env, branch, at)).Code
	}
	want := time.Now().Add(24 * time.Hour).UnixMilli()
	if code := post("preview", "fix", want); code != 200 {
		t.Fatalf("extend: %d", code)
	}
	if st, err := s.getAppState("demo", EnvPreview, "fix"); err != nil || st.ExpiresAt != want {
		t.Fatalf("stored %+v, %v", st, err)
	}
	for _, at := range []int64{0, time.Now().Add(-time.Hour).UnixMilli(), time.Now().Add(31 * 24 * time.Hour).UnixMilli()} {
		if code := post("preview", "fix", at); code != 400 {
			t.Errorf("expires_at %d: %d", at, code)
		}
	}
	if code := post("prod", "main", want); code != 400 {
		t.Errorf("prod lane: %d", code)
	}
}
