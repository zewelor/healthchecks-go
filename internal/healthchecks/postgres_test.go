package healthchecks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const postgresLegacySentinelID = "healthchecks-go-integration"

type postgresFixture struct {
	dsn           string
	sentinelValue string
}

type postgresTestEngine struct {
	*Engine
}

func newPostgresFixture(t *testing.T) *postgresFixture {
	t.Helper()
	if os.Getenv("HC_TEST_POSTGRES") != "1" {
		t.Skip("set HC_TEST_POSTGRES=1 with DB_* set to a disposable local PostgreSQL database")
	}

	dsn := postgresTestDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to disposable PostgreSQL test database: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	// The opt-in test database is disposable. Reset only the application's
	// tables; leave unrelated tables, including the sentinel, in place.
	if _, err := conn.Exec(ctx, `DROP TABLE IF EXISTS public.check_state, public.runtime`); err != nil {
		t.Fatalf("reset application test tables: %v", err)
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS public.healthchecks_legacy_sentinel (
		id text PRIMARY KEY,
		value text NOT NULL
	)`); err != nil {
		t.Fatalf("create legacy sentinel fixture: %v", err)
	}

	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatalf("make test sentinel value: %v", err)
	}
	sentinelValue := hex.EncodeToString(random[:])
	if _, err := conn.Exec(ctx, `INSERT INTO public.healthchecks_legacy_sentinel (id, value)
		VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET value = EXCLUDED.value`, postgresLegacySentinelID, sentinelValue); err != nil {
		t.Fatalf("seed legacy sentinel fixture: %v", err)
	}

	return &postgresFixture{
		dsn:           dsn,
		sentinelValue: sentinelValue,
	}
}

func postgresTestDSN(t *testing.T) string {
	t.Helper()
	get := func(name string, required bool) string {
		value, ok := os.LookupEnv(name)
		if !ok || value == "" {
			if required {
				t.Fatalf("HC_TEST_POSTGRES=1 requires %s", name)
			}
			return ""
		}
		return value
	}

	host := get("DB_HOST", true)
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		t.Fatalf("refusing destructive PostgreSQL tests for non-local DB_HOST %q", host)
	}
	database := get("DB_NAME", true)
	if database != "hc_test" {
		t.Fatalf("refusing destructive PostgreSQL tests unless DB_NAME=hc_test (got %q)", database)
	}
	port := get("DB_PORT", false)
	if port == "" {
		port = "5432"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		t.Fatalf("invalid DB_PORT %q", port)
	}
	sslmode := get("DB_SSLMODE", false)
	if sslmode == "" {
		sslmode = "require"
	}
	query := url.Values{"sslmode": []string{sslmode}}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(get("DB_USER", true), get("DB_PASSWORD", true)),
		Host:     net.JoinHostPort(strings.Trim(host, "[]"), port),
		Path:     "/" + database,
		RawQuery: query.Encode(),
	}
	return u.String()
}

func (f *postgresFixture) open(t *testing.T, config string, now func() time.Time) *postgresTestEngine {
	t.Helper()
	c := parseTestConfig(t, config)
	e, err := OpenEngine(context.Background(), c, now, os.LookupEnv)
	if err != nil {
		t.Fatalf("open PostgreSQL engine: %v", err)
	}
	wrapped := &postgresTestEngine{Engine: e}
	t.Cleanup(func() { wrapped.close(t) })
	return wrapped
}

func (e *postgresTestEngine) close(t *testing.T) {
	t.Helper()
	if e.Engine == nil {
		return
	}
	if err := e.Engine.Close(); err != nil {
		t.Errorf("close PostgreSQL engine: %v", err)
	}
	e.Engine = nil
}

func (f *postgresFixture) assertLegacySentinel(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		t.Fatalf("connect to check legacy sentinel: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var got string
	if err := conn.QueryRow(ctx, `SELECT value FROM public.healthchecks_legacy_sentinel WHERE id = $1`, postgresLegacySentinelID).Scan(&got); err != nil {
		t.Fatalf("read legacy sentinel: %v", err)
	}
	if got != f.sentinelValue {
		t.Fatalf("legacy sentinel changed: got %q, want %q", got, f.sentinelValue)
	}
}

func postgresTestUUID(t *testing.T) string {
	t.Helper()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	random[6] = (random[6] & 0x0f) | 0x40
	random[8] = (random[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(random[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", encoded[:8], encoded[8:12], encoded[12:16], encoded[16:20], encoded[20:])
}

func postgresConfig(id, every, grace string, notify, paused bool, webhookURL string) string {
	config := strings.ReplaceAll(simpleConfig, testUUID, id)
	config = strings.Replace(config, "every: 5m", "every: "+every, 1)
	config = strings.Replace(config, "    grace: 1m", "    grace: "+grace, 1)
	var flags strings.Builder
	if notify {
		flags.WriteString("    notify: true\n")
	}
	if paused {
		flags.WriteString("    paused: true\n")
	}
	if flags.Len() > 0 {
		config = strings.Replace(config, "    grace:", flags.String()+"    grace:", 1)
	}
	if webhookURL != "" {
		config += "webhook:\n  name: integration\n  url: " + strconv.Quote(webhookURL) + "\n"
	}
	return config
}

func postgresPing(t *testing.T, e *Engine, id string, in Input) {
	t.Helper()
	ok, err := e.Ping(id, in)
	if err != nil {
		t.Fatalf("persist %s ping: %v", in.Kind, err)
	}
	if !ok {
		t.Fatalf("known check %s was not found", id)
	}
}

func postgresOnlyCheck(t *testing.T, e *Engine) CheckView {
	t.Helper()
	checks := e.Snapshot()
	if len(checks) != 1 {
		t.Fatalf("got %d checks, want one: %+v", len(checks), checks)
	}
	return checks[0]
}

func (e *postgresTestEngine) databaseTime(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := e.store.conn.QueryRow(context.Background(), "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

func TestPostgresRestartPersistsCheckAndWebhookRetryState(t *testing.T) {
	fixture := newPostgresFixture(t)
	id := postgresTestUUID(t)
	config := postgresConfig(id, "24h", "1m", true, false, "https://example.test/hook")

	first := fixture.open(t, config, time.Now)
	postgresPing(t, first.Engine, id, Input{Kind: "success"})
	postgresPing(t, first.Engine, id, Input{Kind: "start", RID: "run-42"})
	before := postgresOnlyCheck(t, first.Engine)
	first.close(t)

	second := fixture.open(t, config, time.Now)
	view := postgresOnlyCheck(t, second.Engine)
	if view.Status != "up" || !view.LastSuccess.Equal(before.LastSuccess) || !view.NextDue.Equal(before.LastSuccess.Add(24*time.Hour)) {
		t.Fatalf("restart reset the long check interval: %+v, want due %s", view, before.NextDue)
	}
	if view.Started.IsZero() || !view.Started.Equal(before.Started) {
		t.Fatalf("restart lost the active run start: got %s, want %s", view.Started, before.Started)
	}
	postgresPing(t, second.Engine, id, Input{Kind: "success", RID: "run-42"})
	view = postgresOnlyCheck(t, second.Engine)
	if view.Duration == nil || *view.Duration != view.LastSuccess.Sub(before.Started) {
		t.Fatalf("RID completion after restart lost its duration: %+v", view)
	}
	postgresPing(t, second.Engine, id, Input{Kind: "fail"})
	second.close(t)

	third := fixture.open(t, config, func() time.Time { return time.Now().Add(-time.Hour) })
	if view := postgresOnlyCheck(t, third.Engine); view.Status != "down" {
		t.Fatalf("restart lost explicit down state: %+v", view)
	}
	downDelivery := waitForDelivery(t, third.Engine, "down")
	if err := third.finishDelivery(downDelivery, 204, "", nil); err != nil {
		t.Fatal(err)
	}
	postgresPing(t, third.Engine, id, Input{Kind: "success"})
	recovery, _ := third.prepareDelivery(context.Background())
	if recovery == nil || recovery.status != "up" {
		t.Fatal("recovery notification was not available")
	}
	earliest := third.databaseTime(t).Add(2 * time.Second)
	if err := third.finishDelivery(recovery, 503, "2", nil); err != nil {
		t.Fatal(err)
	}
	third.close(t)

	fourth := fixture.open(t, config, func() time.Time { return time.Now().Add(time.Hour) })
	retry := waitForDelivery(t, fourth.Engine, "up")
	if fourth.databaseTime(t).Before(earliest) {
		t.Fatal("restart bypassed the recovery Retry-After gate")
	}
	if err := fourth.finishDelivery(retry, 204, "", nil); err != nil {
		t.Fatal(err)
	}
	if next, _ := fourth.prepareDelivery(context.Background()); next != nil {
		next.cancel()
		t.Fatal("completed recovery was delivered again")
	}
	fourth.close(t)
	fixture.assertLegacySentinel(t)
}

func TestPostgresReplaysCapturedPayloadAfterUnknownSendOutcome(t *testing.T) {
	fixture := newPostgresFixture(t)
	id := postgresTestUUID(t)
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	config := postgresConfig(id, "5m", "1m", true, false, "https://example.test/hook")
	first := fixture.open(t, config, func() time.Time { return now })
	postgresPing(t, first.Engine, id, Input{Kind: "fail"})
	original, _ := first.prepareDelivery(context.Background())
	if original == nil || original.status != "down" || len(original.body) == 0 {
		t.Fatal("missing captured outage payload")
	}
	originalBody := bytes.Clone(original.body)
	originalURL := original.url
	first.close(t) // The request may have reached the receiver before the process stopped.

	now = now.Add(20 * time.Second)
	second := fixture.open(t, config, func() time.Time { return now })
	replay := waitForDelivery(t, second.Engine, "down")
	if replay.url != originalURL || !bytes.Equal(replay.body, originalBody) {
		t.Fatal("restart changed the uncertain delivery's recipient or payload")
	}
	second.finishDelivery(replay, 204, "", nil)
	second.close(t)
	fixture.assertLegacySentinel(t)
}

func TestPostgresRemovedAndReaddedCheckRejectsStaleCompletion(t *testing.T) {
	fixture := newPostgresFixture(t)
	id := postgresTestUUID(t)
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	config := postgresConfig(id, "5m", "1m", true, false, "https://example.test/hook")
	e := fixture.open(t, config, func() time.Time { return now })
	postgresPing(t, e.Engine, id, Input{Kind: "fail"})
	oldDelivery, _ := e.prepareDelivery(context.Background())
	if oldDelivery == nil {
		t.Fatal("missing original outage delivery")
	}
	otherID := postgresTestUUID(t)
	removed := postgresConfig(otherID, "5m", "1m", true, false, "https://example.test/hook")
	if err := e.Reload(parseTestConfig(t, removed)); err != nil {
		t.Fatalf("remove check during delivery: %v", err)
	}
	if err := e.Reload(parseTestConfig(t, config)); err != nil {
		t.Fatalf("re-add check: %v", err)
	}
	if err := e.finishDelivery(oldDelivery, 204, "", nil); err != nil {
		t.Fatalf("complete stale delivery: %v", err)
	}
	view := postgresOnlyCheck(t, e.Engine)
	wantKey := parseTestConfig(t, config).Checks[0].Key
	if view.Key != wantKey || view.Status != "awaiting" {
		t.Fatalf("stale completion changed re-added check: %+v", view)
	}
	if next, _ := e.prepareDelivery(context.Background()); next != nil {
		next.cancel()
		t.Fatal("stale completion marked the new incarnation as notified")
	}
	e.close(t)

	restarted := fixture.open(t, config, func() time.Time { return now })
	if view := postgresOnlyCheck(t, restarted.Engine); view.Status != "awaiting" {
		t.Fatalf("stale completion was persisted to the new incarnation: %+v", view)
	}
	restarted.close(t)
	fixture.assertLegacySentinel(t)
}

func TestPostgresPausedStateSurvivesRestartBeforeUnpause(t *testing.T) {
	fixture := newPostgresFixture(t)
	id := postgresTestUUID(t)
	activeConfig := postgresConfig(id, "24h", "1m", false, false, "")
	pausedConfig := postgresConfig(id, "24h", "1m", false, true, "")
	first := fixture.open(t, activeConfig, time.Now)
	postgresPing(t, first.Engine, id, Input{Kind: "success"})
	if err := first.Reload(parseTestConfig(t, pausedConfig)); err != nil {
		t.Fatalf("pause check: %v", err)
	}
	first.close(t)

	second := fixture.open(t, pausedConfig, func() time.Time { return time.Now().Add(48 * time.Hour) })
	if view := postgresOnlyCheck(t, second.Engine); view.Status != "paused" {
		t.Fatalf("restart lost declared pause: %+v", view)
	}
	earliest := second.databaseTime(t).Add(24 * time.Hour)
	reloadAfterPeerExit(t, second.Engine, parseTestConfig(t, activeConfig))
	view := postgresOnlyCheck(t, second.Engine)
	if view.Status != "awaiting" || !view.LastSuccess.IsZero() || view.NextDue.Before(earliest) || view.NextDue.After(second.databaseTime(t).Add(24*time.Hour)) {
		t.Fatalf("unpause did not start a fresh observation period: %+v", view)
	}
	second.close(t)
	fixture.assertLegacySentinel(t)
}

func TestPostgresRejectsConflictingStartupAndPreservesOtherTables(t *testing.T) {
	fixture := newPostgresFixture(t)
	id := postgresTestUUID(t)
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	config := postgresConfig(id, "5m", "1m", false, false, "")
	first := fixture.open(t, config, func() time.Time { return now })
	other := postgresConfig(id, "1h", "1m", false, false, "")
	instance, err := OpenEngine(context.Background(), parseTestConfig(t, other), func() time.Time { return now }, os.LookupEnv)
	if instance != nil {
		instance.Close()
	}
	if !errors.Is(err, errConfigConflict) {
		t.Fatalf("expected a configuration conflict, got %v", err)
	}
	postgresPing(t, first.Engine, id, Input{Kind: "success"})
	first.close(t)
	second := fixture.open(t, config, func() time.Time { return now })
	if view := postgresOnlyCheck(t, second.Engine); view.Status != "up" {
		t.Fatalf("engine did not persist state after releasing the active lock: %+v", view)
	}
	second.close(t)
	fixture.assertLegacySentinel(t)
}

func TestPostgresRollingHandoff(t *testing.T) {
	fixture := newPostgresFixture(t)
	id := postgresTestUUID(t)
	config := postgresConfig(id, "5m", "1m", false, false, "")
	first := fixture.open(t, config, func() time.Time { return time.Now().Add(-time.Hour) })
	postgresPing(t, first.Engine, id, Input{Kind: "success"})
	due := postgresOnlyCheck(t, first.Engine).LastSuccess.Add(5 * time.Minute)
	postgresPing(t, first.Engine, id, Input{Kind: "fail"})
	second := fixture.open(t, config, func() time.Time { return time.Now().Add(time.Hour) })
	if got := postgresOnlyCheck(t, second.Engine); got.Status != "down" || !got.NextDue.Equal(due) {
		t.Fatalf("new instance reset outage or deadline: %+v", got)
	}
	postgresPing(t, second.Engine, id, Input{Kind: "start", RID: "run"})
	started := postgresOnlyCheck(t, second.Engine).Started
	postgresPing(t, first.Engine, id, Input{Kind: "success", RID: "run"})
	completed := postgresOnlyCheck(t, first.Engine)
	if completed.Duration == nil || *completed.Duration < 0 || *completed.Duration != completed.LastSuccess.Sub(started) {
		t.Errorf("duration across instances = %v", completed.Duration)
	}
	postgresPing(t, first.Engine, id, Input{Kind: "start", RID: "next"})
	first.close(t)
	got := postgresOnlyCheck(t, second.Engine)
	if got.Status != "up" || got.Started.IsZero() || !got.LastSuccess.Equal(completed.LastSuccess) {
		t.Fatalf("handoff lost completion or expired a fresh start: %+v", got)
	}
}

func reloadAfterPeerExit(t *testing.T, e *Engine, config *Config) {
	t.Helper()
	// Closing the client socket can precede release of the backend's locks.
	waitFor(t, "exclusive configuration lock", func() bool {
		err := e.Reload(config)
		if errors.Is(err, errConfigConflict) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	})
}

func waitForDelivery(t *testing.T, e *Engine, status string) *delivery {
	t.Helper()
	var d *delivery
	waitFor(t, "sender takeover for "+status, func() bool {
		d, _ = e.prepareDelivery(context.Background())
		return d != nil
	})
	if d.status != status {
		t.Fatalf("delivery = %s, want %s", d.status, status)
	}
	return d
}

func TestPostgresOverlapRejectsConflictingReload(t *testing.T) {
	fixture := newPostgresFixture(t)
	config := postgresConfig(testUUID, "5m", "1m", false, false, "")
	first := fixture.open(t, config, time.Now)
	second := fixture.open(t, config, time.Now)
	replacement := parseTestConfig(t, postgresConfig(postgresTestUUID(t), "5m", "1m", false, false, ""))
	if err := second.Reload(replacement); !errors.Is(err, errConfigConflict) {
		t.Fatalf("expected a configuration conflict, got %v", err)
	}
	postgresPing(t, first.Engine, testUUID, Input{Kind: "fail"})
	if got := postgresOnlyCheck(t, second.Engine); got.Status != "down" {
		t.Fatalf("conflicting configuration deleted state: %+v", got)
	}
	first.close(t)
	reloadAfterPeerExit(t, second.Engine, replacement)
}

func TestPostgresOverlapSerializesWebhookDelivery(t *testing.T) {
	fixture := newPostgresFixture(t)
	config := postgresConfig(testUUID, "5m", "1m", true, false, "https://example.test/hook")
	first := fixture.open(t, config, time.Now)
	second := fixture.open(t, config, time.Now)
	postgresPing(t, first.Engine, testUUID, Input{Kind: "fail"})
	ctx := context.Background()
	down, _ := first.prepareDelivery(ctx)
	if down == nil || down.status != "down" {
		t.Fatal("missing outage delivery")
	}
	postgresPing(t, second.Engine, testUUID, Input{Kind: "success"})
	if duplicate, _ := second.prepareDelivery(ctx); duplicate != nil {
		t.Fatal("concurrent delivery of pending outage")
	}
	if err := first.finishDelivery(down, 204, "", nil); err != nil {
		t.Fatal(err)
	}
	first.close(t)
	recovery := waitForDelivery(t, second.Engine, "up")
	if err := second.finishDelivery(recovery, 204, "", nil); err != nil {
		t.Fatal(err)
	}
	if next, _ := second.prepareDelivery(ctx); next != nil {
		t.Fatal("duplicate after recovery")
	}
}

func TestPostgresConcurrentHTTPPingsAcrossInstances(t *testing.T) {
	fixture := newPostgresFixture(t)
	config := postgresConfig(testUUID, "5m", "1m", false, false, "")
	first := fixture.open(t, config, time.Now)
	second := fixture.open(t, config, time.Now)
	// A success from another run must not clear the start, in either order.
	path := "/ping/" + testUUID
	started := make(chan int, 1)
	go func() { started <- requestStatus(first.Engine, path+"/start?rid="+testUUID) }()
	success := requestStatus(second.Engine, path+"?rid="+postgresTestUUID(t))
	if start := <-started; start != 200 || success != 200 {
		t.Fatalf("start=%d success=%d", start, success)
	}
	first.close(t)
	second.close(t)
	restarted := fixture.open(t, config, time.Now)
	if got := postgresOnlyCheck(t, restarted.Engine); got.Started.IsZero() || got.LastSuccess.IsZero() {
		t.Fatalf("lost an acknowledged ping: %+v", got)
	}
}
