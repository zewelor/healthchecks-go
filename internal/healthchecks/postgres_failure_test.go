package healthchecks

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// A real network boundary: drop existing connections and reject reconnects
// without changing PostgreSQL or any application configuration.
type databaseProxy struct {
	listener   net.Listener
	target     string
	mu         sync.Mutex
	blocked    bool
	clients    map[net.Conn]struct{}
	wg         sync.WaitGroup
	loseCommit atomic.Bool
}

func newDatabaseProxy(t *testing.T) *databaseProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &databaseProxy{listener: listener, target: net.JoinHostPort(os.Getenv("DB_HOST"), os.Getenv("DB_PORT")), clients: make(map[net.Conn]struct{})}
	p.wg.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			if p.blocked {
				p.mu.Unlock()
				client.Close()
				continue
			}
			p.clients[client] = struct{}{}
			p.wg.Go(func() {
				defer client.Close()
				defer func() { p.mu.Lock(); delete(p.clients, client); p.mu.Unlock() }()
				upstream, err := net.DialTimeout("tcp", p.target, time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				done := make(chan struct{})
				go func() { io.Copy(upstream, client); upstream.Close(); close(done) }()
				p.copyResponses(client, upstream)
				client.Close()
				<-done
			})
			p.mu.Unlock()
		}
	})
	t.Cleanup(func() { listener.Close(); p.block(true); p.wg.Wait() })
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	t.Setenv("DB_HOST", "127.0.0.1")
	t.Setenv("DB_PORT", port)
	return p
}

// Discard a server-confirmed COMMIT before the client receives CommandComplete.
// PostgreSQL's backend frames have a one-byte type, a length including its four
// bytes, and a payload; CommandComplete carries the zero-terminated command tag.
func (p *databaseProxy) copyResponses(client, upstream net.Conn) {
	for {
		var header [5]byte
		if _, err := io.ReadFull(upstream, header[:]); err != nil {
			return
		}
		size := binary.BigEndian.Uint32(header[1:])
		if size < 4 || size > 16<<20 {
			return
		}
		payload := make([]byte, int(size)-4)
		if _, err := io.ReadFull(upstream, payload); err != nil {
			return
		}
		if header[0] == 'C' && string(payload) == "COMMIT\x00" && p.loseCommit.CompareAndSwap(true, false) {
			return
		}
		if _, err := client.Write(header[:]); err != nil {
			return
		}
		if _, err := client.Write(payload); err != nil {
			return
		}
	}
}

func (p *databaseProxy) block(blocked bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = blocked
	if blocked {
		for client := range p.clients {
			client.Close()
		}
	}
}

func requestStatus(e *Engine, path string) int {
	result := httptest.NewRecorder()
	NewHandler(e, "").ServeHTTP(result, httptest.NewRequest("GET", path, nil))
	return result.Code
}

func TestPostgresOutageRejectsPingsAndRetriesSameConfiguration(t *testing.T) {
	fixture := newPostgresFixture(t)
	proxy := newDatabaseProxy(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	config := postgresConfig(testUUID, "24h", "1m", false, false, "")
	e := fixture.open(t, config, func() time.Time { return now })
	postgresPing(t, e.Engine, testUUID, Input{Kind: "fail"})
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	watcher := NewConfigWatcher(path, e.Engine, os.LookupEnv)
	if _, err := watcher.Check(); err != nil {
		t.Fatal(err)
	}
	proxy.block(true)
	if got := requestStatus(e.Engine, "/ping/"+testUUID); got != 503 {
		t.Fatalf("outage ping status=%d", got)
	}
	if got := requestStatus(e.Engine, "/api/v3/status/"); got != 503 {
		t.Fatalf("outage readiness=%d", got)
	}
	if got := requestStatus(e.Engine, "/metrics"); got != 503 {
		t.Fatalf("outage metrics published stale state: %d", got)
	}
	if got := requestStatus(e.Engine, "/healthz"); got != 200 {
		t.Fatalf("outage liveness=%d", got)
	}
	if got := postgresOnlyCheck(t, e.Engine); got.Status != "down" || len(got.Events) != 1 {
		t.Fatalf("rejected ping changed view: %+v", got)
	}
	replacementID := "22222222-2222-4222-8222-222222222222"
	replacement := strings.ReplaceAll(config, testUUID, replacementID)
	if err := os.WriteFile(path, []byte(replacement), 0600); err != nil {
		t.Fatal(err)
	}
	if changed, err := watcher.Check(); err == nil || changed {
		t.Fatal("reload accepted during outage")
	}
	if e.Info().ReloadError == "" || e.Info().StorageError == "" {
		t.Fatal("database failure not visible")
	}
	proxy.block(false)
	if changed, err := watcher.Check(); err != nil || !changed {
		t.Fatalf("same YAML was not retried after recovery: changed=%v err=%v", changed, err)
	}
	if got := requestStatus(e.Engine, "/ping/"+testUUID); got != 404 {
		t.Fatalf("removed UUID accepted: %d", got)
	}
	if got := requestStatus(e.Engine, "/ping/"+replacementID); got != 200 {
		t.Fatalf("replacement ping failed: %d", got)
	}
	if got := requestStatus(e.Engine, "/api/v3/status/"); got != 200 {
		t.Fatalf("readiness did not recover: %d", got)
	}
	e.close(t)
	restarted := fixture.open(t, replacement, func() time.Time { return now })
	if got := postgresOnlyCheck(t, restarted.Engine); got.Status != "up" {
		t.Fatalf("recovered ping not durable: %+v", got)
	}
}

func TestPostgresRetriesAcknowledgementAfterDatabaseOutage(t *testing.T) {
	fixture := newPostgresFixture(t)
	proxy := newDatabaseProxy(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	config := postgresConfig(testUUID, "24h", "1m", true, false, "https://example.test/hook")
	e := fixture.open(t, config, func() time.Time { return now })
	postgresPing(t, e.Engine, testUUID, Input{Kind: "fail"})
	d, _ := e.prepareDelivery(context.Background())
	if d == nil {
		t.Fatal("missing down delivery")
	}
	// Recovery can arrive while the down request is still being accepted.
	postgresPing(t, e.Engine, testUUID, Input{Kind: "success"})
	proxy.block(true)
	if err := e.finishDelivery(d, 204, "", nil); err == nil {
		t.Fatal("acknowledgement succeeded during database outage")
	}
	proxy.block(false)
	if err := e.finishDelivery(d, 204, "", nil); err != nil {
		t.Fatal(err)
	}
	recovery, _ := e.prepareDelivery(context.Background())
	if recovery == nil || recovery.status != "up" {
		t.Fatal("successful down acknowledgement lost recovery")
	}
	if err := e.finishDelivery(recovery, 204, "", nil); err != nil {
		t.Fatal(err)
	}
	e.close(t)
	restarted := fixture.open(t, config, func() time.Time { return now })
	if next, _ := restarted.prepareDelivery(context.Background()); next != nil {
		t.Fatal("acknowledged notification repeated after restart")
	}
}

func TestPostgresHTTPWorkerPreservesRecoveryAcrossOutage(t *testing.T) {
	fixture := newPostgresFixture(t)
	proxy := newDatabaseProxy(t)
	events := make(chan string, 4)
	downAccepted, releaseDown := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseDown) })
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event WebhookEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		events <- event.Status
		if event.Status == "down" {
			close(downAccepted)
			<-releaseDown
		}
		w.WriteHeader(204)
	}))
	defer receiver.Close()
	defer release()
	config := postgresConfig(testUUID, "24h", "1m", true, false, receiver.URL)
	e := fixture.open(t, config, time.Now)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.RunWebhook(ctx) }()
	defer func() { cancel(); <-done }()
	if got := requestStatus(e.Engine, "/ping/"+testUUID+"/fail"); got != 200 {
		t.Fatalf("failure ping=%d", got)
	}
	select {
	case <-downAccepted:
	case <-time.After(3 * time.Second):
		t.Fatal("down HTTP request not received")
	}
	if got := requestStatus(e.Engine, "/ping/"+testUUID); got != 200 {
		t.Fatalf("recovery ping=%d", got)
	}
	proxy.block(true)
	release()
	waitFor(t, "failed acknowledgement to be visible", func() bool { return e.Info().StorageError != "" })
	proxy.block(false)
	if got := receiveWebhookStatus(t, events); got != "down" {
		t.Fatalf("first HTTP notification=%s", got)
	}
	if got := receiveWebhookStatus(t, events); got != "up" {
		t.Fatalf("second HTTP notification=%s", got)
	}
	waitFor(t, "durable recovery acknowledgement", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		s := e.checks[testUUID]
		return !s.notifiedDown && s.pending == nil && s.flight == nil
	})
	cancel()
	<-done
	e.close(t)
	restarted := fixture.open(t, config, time.Now)
	if next, _ := restarted.prepareDelivery(context.Background()); next != nil {
		t.Fatal("completed HTTP lifecycle was not durable")
	}
}

func TestPostgresWriteFailureRollsBackPingAndConfigWithoutCancelingFlight(t *testing.T) {
	fixture := newPostgresFixture(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	config := postgresConfig(testUUID, "24h", "1m", true, false, "https://example.test/hook")
	e := fixture.open(t, config, func() time.Time { return now })
	postgresPing(t, e.Engine, testUUID, Input{Kind: "fail"})
	d, _ := e.prepareDelivery(context.Background())
	if d == nil {
		t.Fatal("missing durable flight")
	}
	admin, err := pgx.Connect(context.Background(), fixture.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	_, err = admin.Exec(context.Background(), `CREATE FUNCTION public.hc_test_reject_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated disk write failure'; END $$;
CREATE TRIGGER hc_test_reject_write BEFORE INSERT OR UPDATE OR DELETE ON public.check_state FOR EACH ROW EXECUTE FUNCTION public.hc_test_reject_write()`)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), `DROP TRIGGER IF EXISTS hc_test_reject_write ON public.check_state; DROP FUNCTION IF EXISTS public.hc_test_reject_write()`)
	for _, mode := range []PingLogMode{PingLogMetadata, PingLogFull, PingLogOff} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			e.SetPingLogMode(mode)
			output := capturePingLogs(t, slog.LevelInfo)
			if _, err := e.Ping(testUUID, Input{Kind: "success", Body: "private data"}); err == nil {
				t.Fatal("ping accepted despite failed write")
			}
			if strings.Contains(output.String(), "Ping accepted") || strings.Contains(output.String(), "private data") || !strings.Contains(output.String(), `"level":"ERROR"`) || !strings.Contains(output.String(), "Ping could not be saved") {
				t.Fatalf("failed transaction logged incorrectly: %s", output.String())
			}
		})
	}
	replacement := strings.ReplaceAll(config, testUUID, "22222222-2222-4222-8222-222222222222")
	if err := e.Reload(parseTestConfig(t, replacement)); err == nil {
		t.Fatal("reload accepted despite failed write")
	}
	if d.ctx.Err() != nil {
		t.Fatal("failed reload canceled an active delivery")
	}
	if got := postgresOnlyCheck(t, e.Engine); got.Status != "down" || len(got.Events) != 1 {
		t.Fatalf("failed transaction changed check: %+v", got)
	}
	if _, err = admin.Exec(context.Background(), `DROP TRIGGER hc_test_reject_write ON public.check_state; DROP FUNCTION public.hc_test_reject_write()`); err != nil {
		t.Fatal(err)
	}
	if err := e.finishDelivery(d, 204, "", nil); err != nil {
		t.Fatal(err)
	}
	e.close(t)
	restarted := fixture.open(t, config, func() time.Time { return now })
	if got := postgresOnlyCheck(t, restarted.Engine); got.Status != "down" {
		t.Fatalf("failed ping was persisted: %+v", got)
	}
	if next, _ := restarted.prepareDelivery(context.Background()); next != nil {
		t.Fatal("successful delivery was not recorded after write recovery")
	}
}

func TestPostgresRejectsUnknownSchemaVersion(t *testing.T) {
	fixture := newPostgresFixture(t)
	config := postgresConfig(testUUID, "24h", "1m", false, false, "")
	e := fixture.open(t, config, time.Now)
	postgresPing(t, e.Engine, testUUID, Input{Kind: "fail"})
	e.close(t)
	admin, err := pgx.Connect(context.Background(), fixture.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	if _, err := admin.Exec(context.Background(), `UPDATE public.runtime SET version=2`); err != nil {
		t.Fatal(err)
	}
	failed, err := OpenEngine(context.Background(), parseTestConfig(t, config), time.Now, os.LookupEnv)
	if failed != nil {
		failed.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "unsupported database schema version") {
		t.Fatalf("unknown version accepted or hidden: %v", err)
	}
	if _, err := admin.Exec(context.Background(), `UPDATE public.runtime SET version=1`); err != nil {
		t.Fatal(err)
	}
	restarted := fixture.open(t, config, time.Now)
	if got := postgresOnlyCheck(t, restarted.Engine); got.Status != "down" {
		t.Fatal("version rejection changed state")
	}
}

func TestPostgresAcknowledgementRollbackDoesNotRedeliverPermanentFailure(t *testing.T) {
	fixture := newPostgresFixture(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	config := postgresConfig(testUUID, "24h", "1m", true, false, "https://example.test/hook")
	e := fixture.open(t, config, func() time.Time { return now })
	postgresPing(t, e.Engine, testUUID, Input{Kind: "fail"})
	ctx := context.Background()
	d, _ := e.prepareDelivery(ctx)
	if d == nil {
		t.Fatal("missing down delivery")
	}

	// Reject the write after finishDelivery has updated the in-memory state.
	admin, err := pgx.Connect(ctx, fixture.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `ALTER TABLE public.check_state ADD CONSTRAINT reject_ack CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if err := e.finishDelivery(d, http.StatusBadRequest, "", nil); err == nil || !strings.Contains(err.Error(), "SQLSTATE 23514") {
		t.Fatalf("expected check constraint violation during acknowledgement, got %v", err)
	}
	if _, err := admin.Exec(ctx, `ALTER TABLE public.check_state DROP CONSTRAINT reject_ack`); err != nil {
		t.Fatal(err)
	}
	if err := e.finishDelivery(d, http.StatusBadRequest, "", nil); err != nil {
		t.Fatal(err)
	}
	if next, wait := e.prepareDelivery(ctx); next != nil || wait != 0 {
		t.Fatalf("unexpected retry after HTTP 400 acknowledgement: delivery=%v wait=%s", next != nil, wait)
	}
}

func TestPostgresAcknowledgementRetryKeepsOriginalReceiverDeadline(t *testing.T) {
	fixture := newPostgresFixture(t)
	proxy := newDatabaseProxy(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	config := postgresConfig(testUUID, "24h", "1m", true, false, "https://example.test/hook")
	e := fixture.open(t, config, func() time.Time { return now })
	postgresPing(t, e.Engine, testUUID, Input{Kind: "fail"})
	d, _ := e.prepareDelivery(context.Background())
	if d == nil {
		t.Fatal("missing down delivery")
	}
	proxy.block(true)
	if err := e.finishDelivery(d, 503, "60", nil); err == nil {
		t.Fatal("acknowledgement succeeded during database outage")
	}
	now = now.Add(5 * time.Minute)
	proxy.block(false)
	if err := e.finishDelivery(d, 503, "60", nil); err != nil {
		t.Fatal(err)
	}
	if next, wait := e.prepareDelivery(context.Background()); next == nil || wait != 0 {
		t.Fatalf("Retry-After restarted after acknowledgement retry: delivery=%v wait=%s", next != nil, wait)
	}
}

func TestPostgresReloadsCommittedPingAfterLostCommitResponse(t *testing.T) {
	fixture := newPostgresFixture(t)
	proxy := newDatabaseProxy(t)
	config := postgresConfig(testUUID, "24h", "1m", false, false, "")
	e := fixture.open(t, config, time.Now)
	postgresPing(t, e.Engine, testUUID, Input{Kind: "fail"})
	before := e.databaseTime(t)
	proxy.loseCommit.Store(true)
	if _, err := e.Ping(testUUID, Input{Kind: "success"}); err == nil {
		t.Fatal("client did not observe lost COMMIT response")
	}
	if proxy.loseCommit.Load() {
		t.Fatal("proxy did not observe PostgreSQL COMMIT completion")
	}
	got := postgresOnlyCheck(t, e.Engine)
	if got.Status != "up" || got.LastSuccess.Before(before) || got.LastSuccess.After(e.databaseTime(t)) {
		t.Fatalf("reconnect overwrote committed ping with old RAM: %+v", got)
	}
	e.close(t)
	restarted := fixture.open(t, config, time.Now)
	if after := postgresOnlyCheck(t, restarted.Engine); after.Status != "up" || !after.LastSuccess.Equal(got.LastSuccess) {
		t.Fatalf("uncertain commit did not remain durable: %+v", after)
	}
}

func TestPostgresWatcherReconcilesRollbackAfterLostCommit(t *testing.T) {
	fixture := newPostgresFixture(t)
	proxy := newDatabaseProxy(t)
	original := postgresConfig(testUUID, "5m", "1m", false, false, "")
	e := fixture.open(t, original, time.Now)
	path := filepath.Join(t.TempDir(), "config.yml")
	watcher := NewConfigWatcher(path, e.Engine, os.LookupEnv)
	apply := func(yaml string) error {
		t.Helper()
		if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := watcher.Check()
		return err
	}
	if err := apply(original); err != nil {
		t.Fatal(err)
	}
	postgresPing(t, e.Engine, testUUID, Input{Kind: "fail"})
	proxy.loseCommit.Store(true)
	if err := apply(strings.Replace(original, "every: 5m", "every: 1h", 1)); err == nil || proxy.loseCommit.Load() {
		t.Fatal("expected a committed reload with a lost response")
	}
	if err := apply(original); err != nil {
		t.Fatal(err)
	}
	if got := requestStatus(e.Engine, "/api/v3/status/"); got != 200 {
		t.Fatalf("readiness after reverting YAML = %d", got)
	}
	if got := postgresOnlyCheck(t, e.Engine); got.Status != "down" {
		t.Fatal("rollback cleared the outage")
	}
	postgresPing(t, e.Engine, testUUID, Input{Kind: "success"})
	if got := postgresOnlyCheck(t, e.Engine); got.NextDue.Sub(got.LastSuccess) != 5*time.Minute {
		t.Fatalf("rollback did not restore the declared interval: %+v", got)
	}
}

func TestPostgresStaleReconnectReleasesSender(t *testing.T) {
	fixture := newPostgresFixture(t)
	config := postgresConfig(testUUID, "5m", "1m", true, false, "https://example.test/hook")
	active := fixture.open(t, config, time.Now)
	proxy := newDatabaseProxy(t)
	stale := fixture.open(t, config, time.Now)
	proxy.block(true)
	if stale.Ready() == nil {
		t.Fatal("disconnected peer still ready")
	}
	changed := strings.Replace(config, "every: 5m", "every: 1h", 1)
	reloadAfterPeerExit(t, active.Engine, parseTestConfig(t, changed))
	postgresPing(t, active.Engine, testUUID, Input{Kind: "fail"})
	active.close(t)
	proxy.block(false)
	if got := requestStatus(stale.Engine, "/ping/"+testUUID); got != 503 {
		t.Fatalf("stale config ping=%d", got)
	}
	current := fixture.open(t, changed, time.Now)
	waitForDelivery(t, current.Engine, "down")
}

func TestPostgresSenderTakeoverPreservesRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		oldStatus, replayStatus int
		replayFirst, retry      bool
	}{
		{"old fails first", 500, 204, false, false},
		{"old succeeds first", 204, 500, false, false},
		{"replay fails first", 204, 500, true, false},
		{"replay succeeds first", 500, 204, true, false},
		{"old succeeds during retry", 204, 500, false, true},
		{"old succeeds after retry fails", 204, 500, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPostgresFixture(t)
			port := os.Getenv("DB_PORT")
			proxy := newDatabaseProxy(t)
			config := postgresConfig(testUUID, "5m", "1m", true, false, "https://example.test/hook")
			first := fixture.open(t, config, time.Now)
			t.Setenv("DB_PORT", port)
			second := fixture.open(t, config, time.Now)
			ctx := context.Background()
			postgresPing(t, first.Engine, testUUID, Input{Kind: "fail"})
			old, _ := first.prepareDelivery(ctx)
			if old == nil {
				t.Fatal("missing initial delivery")
			}
			proxy.block(true)
			if first.Ready() == nil {
				t.Fatal("sender retained its session")
			}
			replay := waitForDelivery(t, second.Engine, "down")
			if tc.retry {
				// Retry immediately while the original request is still in flight.
				if err := second.finishDelivery(replay, 500, "0", nil); err != nil {
					t.Fatal(err)
				}
				replay, _ = second.prepareDelivery(ctx)
				if replay == nil || replay.status != "down" {
					t.Fatal("missing outage retry")
				}
			}
			postgresPing(t, second.Engine, testUUID, Input{Kind: "success"})
			proxy.block(false)
			finish := func(e *Engine, d *delivery, code int) {
				t.Helper()
				if err := e.finishDelivery(d, code, "", nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.replayFirst {
				finish(second.Engine, replay, tc.replayStatus)
				finish(first.Engine, old, tc.oldStatus)
			} else {
				finish(first.Engine, old, tc.oldStatus)
				finish(second.Engine, replay, tc.replayStatus)
			}
			next, _ := second.prepareDelivery(ctx)
			if next == nil || next.status != "up" {
				t.Fatal("successful outage notification lost its recovery")
			}
			finish(second.Engine, next, 204)
			if extra, _ := second.prepareDelivery(ctx); extra != nil {
				t.Fatal("duplicate after acknowledged recovery")
			}
		})
	}
}

func acknowledgeWebhook(t *testing.T, e *Engine, d *delivery) {
	t.Helper()
	if err := e.finishDelivery(d, 204, "", nil); err != nil {
		t.Fatal(err)
	}
}

func overlappingWebhooks(t *testing.T, fixture *postgresFixture, config, late string) (*postgresTestEngine, *postgresTestEngine, *delivery, *delivery) {
	t.Helper()
	port := os.Getenv("DB_PORT")
	proxy := newDatabaseProxy(t)

	first := fixture.open(t, config, time.Now)
	t.Setenv("DB_PORT", port)
	second := fixture.open(t, config, time.Now)
	postgresPing(t, first.Engine, testUUID, Input{Kind: "fail"})
	change, want := "success", "up"
	if late == "up" {
		acknowledgeWebhook(t, first.Engine, waitForDelivery(t, first.Engine, "down"))
		postgresPing(t, first.Engine, testUUID, Input{Kind: "success"})
		change, want = "fail", "down"
	}
	original := waitForDelivery(t, first.Engine, late)
	proxy.block(true)
	if first.Ready() == nil {
		t.Fatal("original sender did not lose its session")
	}
	acknowledgeWebhook(t, second.Engine, waitForDelivery(t, second.Engine, late))
	postgresPing(t, second.Engine, testUUID, Input{Kind: change})
	opposite := waitForDelivery(t, second.Engine, want)

	proxy.block(false)
	return first, second, original, opposite
}

func TestPostgresReconcilesOverlappingWebhooks(t *testing.T) {
	for _, tc := range []struct {
		name, late                         string
		rejectOpposite, changeAfterFailure bool
	}{
		{"late outage", "down", false, false},
		{"late recovery", "up", false, false},
		{"new outage after failed correction", "down", false, true},
		{"permanent recovery error", "down", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPostgresFixture(t)
			config := postgresConfig(testUUID, "5m", "1m", true, false, "https://example.test/hook")
			first, second, original, opposite := overlappingWebhooks(t, fixture, config, tc.late)
			// The receiver may have applied the two statuses in either order.
			// PostgreSQL sees the original success while the opposite is pending.
			acknowledgeWebhook(t, first.Engine, original)
			if tc.rejectOpposite {
				if err := second.finishDelivery(opposite, 400, "", nil); err != nil {
					t.Fatal(err)
				}
				got := postgresOnlyCheck(t, second.Engine)
				if next, _ := second.prepareDelivery(context.Background()); next != nil || !strings.Contains(got.DeliveryError, "400") {
					t.Fatalf("permanent error = %q, retried = %v", got.DeliveryError, next != nil)
				}
				return
			}
			acknowledgeWebhook(t, second.Engine, opposite)
			first.close(t)
			second.close(t)

			restarted := fixture.open(t, config, time.Now)
			correction := waitForDelivery(t, restarted.Engine, opposite.status)
			if tc.changeAfterFailure {
				if err := restarted.finishDelivery(correction, 503, "0", nil); err != nil {
					t.Fatal(err)
				}
				postgresPing(t, restarted.Engine, testUUID, Input{Kind: "fail"})
				correction = waitForDelivery(t, restarted.Engine, "down")
			}
			acknowledgeWebhook(t, restarted.Engine, correction)
			if next, _ := restarted.prepareDelivery(context.Background()); next != nil {
				t.Fatal("repeated the correction")
			}
		})
	}
}

func TestPostgresDelayedSuccessCannotAcknowledgeNewOutage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inFlight bool
		want     string
	}{
		{"before dispatch", false, "down"},
		{"failed dispatch", true, "down"},
		{"recovered during failed dispatch", true, "up"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPostgresFixture(t)
			config := postgresConfig(testUUID, "5m", "1m", true, false, "https://example.test/hook")
			first, second, original, recovery := overlappingWebhooks(t, fixture, config, "down")
			acknowledgeWebhook(t, second.Engine, recovery)
			postgresPing(t, second.Engine, testUUID, Input{Kind: "fail"})
			var outage *delivery
			if tc.inFlight {
				outage = waitForDelivery(t, second.Engine, "down")
			}
			if tc.want == "up" {
				postgresPing(t, second.Engine, testUUID, Input{Kind: "success"})
			}
			acknowledgeWebhook(t, first.Engine, original)
			if outage != nil {
				if err := second.finishDelivery(outage, 503, "0", nil); err != nil {
					t.Fatal(err)
				}
			}
			next, _ := second.prepareDelivery(context.Background())
			if next == nil || next.status != tc.want {
				t.Fatalf("old success suppressed the current %s notification", tc.want)
			}
			acknowledgeWebhook(t, second.Engine, next)
			if extra, _ := second.prepareDelivery(context.Background()); extra != nil {
				t.Fatal("repeated the confirmed status")
			}
		})
	}
}

func TestPostgresLateOutageDuringSenderShutdown(t *testing.T) {
	fixture := newPostgresFixture(t)
	port := os.Getenv("DB_PORT")
	proxy := newDatabaseProxy(t)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	events := make(chan string, 4)
	var requests atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event WebhookEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if requests.Add(1) == 1 {
			close(started)
			<-release
		}
		events <- event.Status
		w.WriteHeader(204)
	}))
	defer receiver.Close()
	config := postgresConfig(testUUID, "5m", "1m", true, false, receiver.URL)
	first := fixture.open(t, config, time.Now)
	t.Setenv("DB_PORT", port)
	second := fixture.open(t, config, time.Now)
	cancel, done := startWebhookWorker(t, first.Engine)
	defer func() { cancel(); unblock(); <-done }()
	postgresPing(t, first.Engine, testUUID, Input{Kind: "fail"})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("original request did not start")
	}

	// Leave the first worker's dead session undetected until it tries to
	// acknowledge the HTTP response during shutdown.
	proxy.block(true)
	send := func(status string) {
		t.Helper()
		d := waitForDelivery(t, second.Engine, status)
		code, retryAfter, err := deliverWebhook(receiver.Client(), d)
		if err != nil || code != 204 {
			t.Fatalf("deliver %s: HTTP %d, error %v", status, code, err)
		}
		if err := second.finishDelivery(d, code, retryAfter, nil); err != nil {
			t.Fatal(err)
		}
	}
	send("down")
	postgresPing(t, second.Engine, testUUID, Input{Kind: "success"})
	send("up")
	cancel()
	proxy.block(false)
	unblock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("sender did not finish shutdown")
	}
	send("up")
	for _, want := range []string{"down", "up", "down", "up"} {
		if got := receiveWebhookStatus(t, events); got != want {
			t.Fatalf("receiver got %s, want %s", got, want)
		}
	}
	if next, _ := second.prepareDelivery(context.Background()); next != nil {
		t.Fatal("duplicate after corrective recovery")
	}
}
