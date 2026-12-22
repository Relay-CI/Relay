package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func routeState(t *testing.T) {
	t.Helper()
	t.Setenv("STATION_STATE_DIR", t.TempDir())
	t.Setenv("STATION_PROXY_BIND", "127.0.0.1")
}

func journaled(t *testing.T, app string) *SlotRecord {
	t.Helper()
	rec := normalizeSlotRecord(&SlotRecord{App: app, ProxyPort: 1234, PID: 42, ActiveUpstream: "127.0.0.1:1", ActiveSlot: "blue", TrafficMode: "edge"})
	if err := saveSlotRecord(rec); err != nil {
		t.Fatal(err)
	}
	if rec.Journal == "" {
		t.Fatal("journal not initialized")
	}
	return rec
}

func TestRouteJournalTornWrites(t *testing.T) {
	routeState(t)
	rec := journaled(t, "torn")
	next := *rec
	next.ActiveUpstream = "127.0.0.1:2"
	before, err := os.ReadFile(journalPath(rec))
	if err != nil {
		t.Fatal(err)
	}
	if err := saveRouteSwap(&next); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(journalPath(rec))
	if len(after) != 2*routeSlotSize || len(before) != len(after) {
		t.Fatalf("journal is not preallocated: %d %d", len(before), len(after))
	}
	first, last := -1, 0
	for i := range after {
		if after[i] != before[i] {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	// Interrupt the write after every byte, both front to back and back to front.
	for cut := first; cut <= last+1; cut++ {
		for _, reverse := range []bool{false, true} {
			mix := append([]byte(nil), before...)
			if reverse {
				copy(mix[cut:], after[cut:])
			} else {
				copy(mix[:cut], after[:cut])
			}
			if err := os.WriteFile(journalPath(rec), mix, 0600); err != nil {
				t.Fatal(err)
			}
			got := loadSlotRecord("torn")
			complete := string(mix) == string(after)
			if got == nil || !complete && (got.Generation != rec.Generation || got.ActiveUpstream != rec.ActiveUpstream) ||
				complete && got.Generation != next.Generation {
				t.Fatalf("cut %d reverse %v: got %+v", cut, reverse, got)
			}
		}
	}
	// One flipped bit anywhere in the newest record falls back to the older one.
	for i := first; i <= last; i++ {
		mix := append([]byte(nil), after...)
		mix[i] ^= 1
		_ = os.WriteFile(journalPath(rec), mix, 0600)
		if got := loadSlotRecord("torn"); got == nil || got.Generation != rec.Generation {
			t.Fatalf("corrupt byte %d: got %+v", i, got)
		}
	}
	// With both records gone there is no route, but the listener stays known.
	_ = os.WriteFile(journalPath(rec), make([]byte, len(after)), 0600)
	if got := loadSlotRecord("torn"); got != nil {
		t.Fatalf("invented a route: %+v", got)
	}
	if id := loadProxyIdentity("torn"); id == nil || id.PID != 42 || id.ProxyPort != 1234 {
		t.Fatalf("identity lost: %+v", id)
	}
}

func TestRouteJournalSelection(t *testing.T) {
	routeState(t)
	rec := journaled(t, "pick")
	for i := 0; i < 5; i++ {
		rec.ActiveUpstream = fmt.Sprintf("127.0.0.1:%d", 10+i)
		if err := saveRouteSwap(rec); err != nil {
			t.Fatal(err)
		}
		if got := loadSlotRecord("pick"); got == nil || got.Generation != rec.Generation || got.ActiveUpstream != rec.ActiveUpstream {
			t.Fatalf("got %+v want %+v", got, rec)
		}
	}
	f, err := os.OpenFile(journalPath(rec), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Valid checksums, but records of another listener lifetime or app.
	for _, change := range []func(*SlotRecord){
		func(r *SlotRecord) { r.PID++ },
		func(r *SlotRecord) { r.App = "other" },
		func(r *SlotRecord) { r.ProxyPort++ },
		func(r *SlotRecord) { r.Journal = strings.Repeat("0", 24) },
	} {
		bad := *rec
		bad.Generation++
		change(&bad)
		if err := writeRoute(f, &bad); err != nil {
			t.Fatal(err)
		}
		if got := loadSlotRecord("pick"); got == nil || got.Generation != rec.Generation {
			t.Fatalf("accepted foreign record: %+v", got)
		}
	}
	// A new listener lifetime removes the old journal.
	old := journalPath(rec)
	rec.Journal, rec.PID = "", 43
	if err := saveSlotRecord(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("old journal kept")
	}
}

func TestRouteJournalSyncFailure(t *testing.T) {
	routeState(t)
	rec := journaled(t, "eio")
	sync := routeSync
	defer func() { routeSync = sync }()
	routeSync = func(*os.File) error { return syscall.EIO }
	next := *rec
	next.ActiveUpstream = "127.0.0.1:2"
	if err := saveRouteSwap(&next); !errors.Is(err, syscall.EIO) {
		t.Fatal(err)
	}
	if got := loadSlotRecord("eio"); got == nil || got.ActiveUpstream != rec.ActiveUpstream || next.Generation != rec.Generation {
		t.Fatalf("failed write became visible: %+v", got)
	}
	routeSync = sync
	if err := saveRouteSwap(&next); err != nil {
		t.Fatal(err)
	}
	if got := loadSlotRecord("eio"); got == nil || got.ActiveUpstream != "127.0.0.1:2" {
		t.Fatalf("retry lost: %+v", got)
	}
}

// proxyFixture runs a real listener process in front of named backends.
func proxyFixture(t *testing.T, app string) (rec *SlotRecord, backend func(string) string, get func() string) {
	t.Helper()
	routeState(t)
	backend = func(name string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, name) }))
		t.Cleanup(s.Close)
		return strings.TrimPrefix(s.URL, "http://")
	}
	port, err := findFreePort()
	if err != nil {
		t.Fatal(err)
	}
	rec = normalizeSlotRecord(&SlotRecord{App: app, ProxyPort: port, ActiveUpstream: backend("first"), ActiveSlot: "blue", TrafficMode: "edge"})
	unlock, err := lockProxy(app)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := launchProxy(rec); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		id := loadProxyIdentity(app)
		os.RemoveAll(proxyDir(app))
		if id != nil && isProxyProcess(id) {
			_ = killProcess(id.PID)
		}
	})
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	get = func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/", port), nil)
		resp, err := client.Do(req)
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if got := get(); got != "first" {
		t.Fatal(got)
	}
	return rec, backend, get
}

func swapTo(app, upstream string) (*SlotRecord, error) {
	unlock, err := lockProxy(app)
	if err != nil {
		return nil, err
	}
	defer unlock()
	rec := loadSlotRecord(app)
	if rec == nil {
		return nil, fmt.Errorf("no route")
	}
	prev := *rec
	rec.ActiveUpstream = upstream
	_, err = commitRoute(&prev, rec)
	return rec, err
}

func TestRouteCommitConcurrent(t *testing.T) {
	first, backend, get := proxyFixture(t, "conc")
	names := []string{"a", "b", "c", "d"}
	addr := map[string]string{}
	for _, n := range names {
		addr[n] = backend(n)
	}
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				if _, err := swapTo("conc", addr[n]); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	got := loadSlotRecord("conc")
	if got.Generation != first.Generation+100 {
		t.Fatalf("lost updates: generation %d, started at %d", got.Generation, first.Generation)
	}
	if body := get(); addr[body] != got.ActiveUpstream {
		t.Fatalf("serving %q, stored %s", body, got.ActiveUpstream)
	}
	// A writer that dies after staging must not change anything.
	c, err := net.Dial("unix", proxyControlPath("conc"))
	if err != nil {
		t.Fatal(err)
	}
	fake := fmt.Sprintf(`{"app":"conc","generation":%d,"pid":%d,"proxy_port":%d,"journal":%q,"active_upstream":%q}`, got.Generation+1, got.PID, got.ProxyPort, got.Journal, backend("ghost"))
	fmt.Fprintf(c, "stage %d\n%s", len(fake), fake)
	c.Close()
	time.Sleep(50 * time.Millisecond)
	if body := get(); body == "ghost" {
		t.Fatal("uncommitted route is live")
	}
}

func TestRouteCommitRestoresOnActivationFailure(t *testing.T) {
	rec, backend, get := proxyFixture(t, "stall")
	if err := syscall.Kill(rec.PID, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	_, err := swapTo("stall", backend("second"))
	stored := loadSlotRecord("stall")
	_ = syscall.Kill(rec.PID, syscall.SIGCONT)
	if !errors.Is(err, errRouteRestored) {
		t.Fatalf("unconfirmed switch reported %v", err)
	}
	if stored == nil || stored.ActiveUpstream != rec.ActiveUpstream || stored.Generation != rec.Generation+2 {
		t.Fatalf("failed route left on disk: %+v", stored)
	}
	// The listener also ends up on the restored route, not on the queued one.
	deadline := time.Now().Add(2 * time.Second)
	for notifyProxy(stored, time.Second) != nil {
		if time.Now().After(deadline) {
			t.Fatal("restored generation never became live")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if body := get(); body != "first" {
		t.Fatalf("serving %q", body)
	}
	if _, err := swapTo("stall", backend("third")); err != nil || get() != "third" {
		t.Fatalf("switch after recovery: %v", err)
	}
}

func TestRouteCommitSlowDisk(t *testing.T) {
	_, backend, get := proxyFixture(t, "slow")
	sync := routeSync
	defer func() { routeSync = sync }()
	routeSync = func(f *os.File) error { time.Sleep(2500 * time.Millisecond); return sync(f) }
	if _, err := swapTo("slow", backend("second")); err != nil {
		t.Fatalf("durable route reported as failed: %v", err)
	}
	if body := get(); body != "second" {
		t.Fatal(body)
	}
}

func TestProxyRestartsOnStoredRoute(t *testing.T) {
	_, backend, get := proxyFixture(t, "crash")
	rec, err := swapTo("crash", backend("second"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(rec.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for get() != "second" {
		if time.Now().After(deadline) {
			t.Fatalf("listener not restarted: %s", get())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if again := loadSlotRecord("crash"); again.PID == rec.PID || again.Generation <= rec.Generation {
		t.Fatalf("%+v", again)
	}
	if _, err := swapTo("crash", backend("third")); err != nil || get() != "third" {
		t.Fatalf("switch after restart: %v", err)
	}
}
