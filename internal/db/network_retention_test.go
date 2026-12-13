package db

import (
	"strings"
	"testing"
	"time"

	"github.com/ocochard/cmonit/internal/parser"
)

func TestMigrateV21NormalizesNetworkTimestamps(t *testing.T) {
	d := openFresh(t)
	rollBackVersionTo(t, d, 20)
	if _, err := d.Exec(`DROP INDEX idx_network_metrics_retention`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO network_metrics (host_id, service_name, collected_at) VALUES
		('h1', 'eth0', '2026-12-13 12:00:00.357627 +0000 UTC'),
		('h1', 'eth0', '2026-12-13 13:00:00.1 +0100 CET'),
		('h1', 'eth0', '2026-12-13 12:00:00 +0000 UTC')`); err != nil {
		t.Fatal(err)
	}
	if err := migrateSchema(d, 20, currentSchemaVersion); err != nil {
		t.Fatal(err)
	}
	if version, err := getSchemaVersion(d); err != nil || version != 21 {
		t.Fatalf("schema version = %d, err = %v; want 21", version, err)
	}
	if n := count(t, d, `SELECT COUNT(*) FROM pragma_index_info('idx_network_metrics_retention') WHERE seqno = 0 AND name = 'collected_at'`); n != 1 {
		t.Fatal("expected retention index on collected_at")
	}
	var got string
	if err := d.QueryRow(`SELECT group_concat(ts, '|') FROM (
		SELECT CAST(collected_at AS TEXT) AS ts FROM network_metrics
		WHERE host_id = 'h1' AND service_name = 'eth0' ORDER BY collected_at DESC
	)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	want := "2026-12-13 12:00:00.357627000|2026-12-13 12:00:00.100000000|2026-12-13 12:00:00.000000000"
	if got != want {
		t.Fatalf("timestamps in latest-sample order = %q, want %q", got, want)
	}
}

func TestMigrateV21RollsBackOnInvalidNetworkTimestamp(t *testing.T) {
	d := openFresh(t)
	rollBackVersionTo(t, d, 20)
	if _, err := d.Exec(`INSERT INTO network_metrics (host_id, service_name, collected_at) VALUES
		('h1', 'eth0', '2026-12-13 12:00:00 +0000 UTC'),
		('h1', 'eth0', 'invalid')`); err != nil {
		t.Fatal(err)
	}
	if err := migrateSchema(d, 20, currentSchemaVersion); err == nil || !strings.Contains(err.Error(), "unrecognized network_metrics.collected_at") {
		t.Fatalf("migration error = %v; want invalid timestamp error", err)
	}
	if version, err := getSchemaVersion(d); err != nil || version != 20 {
		t.Fatalf("schema version = %d, err = %v; want 20", version, err)
	}
	if n := count(t, d, `SELECT COUNT(*) FROM network_metrics WHERE collected_at = '2026-12-13 12:00:00 +0000 UTC'`); n != 1 {
		t.Fatal("migration changed an existing timestamp despite rollback")
	}
}

func TestPruneOldDataIncludesNetworkMetrics(t *testing.T) {
	d := openFresh(t)
	d.SetMaxOpenConns(1)
	now := time.Now().UTC()
	if _, err := d.Exec(`WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO network_metrics (host_id, service_name, collected_at)
	SELECT 'h1', 'eth0', ? FROM seq`, networkRetentionBatchSize+1, now.AddDate(0, 0, -3).Format(networkCollectedAtFormat)); err != nil {
		t.Fatal(err)
	}
	for _, sample := range []struct {
		name string
		at   time.Time
	}{
		{"expired", now.AddDate(0, 0, -2)},
		{"recent", now.Add(-time.Hour)},
	} {
		if err := StoreNetworkMetrics(d, "h1", &parser.Service{
			Name: sample.name, Type: 8, Link: &parser.NetworkLink{},
			CollectedSec: sample.at.Unix(), CollectedUsec: 123456,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := PruneOldData(d, 1); err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, `SELECT COUNT(*) FROM network_metrics`); n != 1 {
		t.Fatalf("network samples left after pruning = %d, want 1", n)
	}
	var name, got string
	if err := d.QueryRow(`SELECT service_name, CAST(collected_at AS TEXT) FROM network_metrics`).Scan(&name, &got); err != nil {
		t.Fatal(err)
	}
	want := now.Add(-time.Hour).Format("2006-01-02 15:04:05") + ".123456000"
	if name != "recent" || got != want {
		t.Fatalf("remaining sample = (%q, %q), want (recent, %q)", name, got, want)
	}
}

func TestPruneNetworkMetricsKeepsCutoff(t *testing.T) {
	d := openFresh(t)
	cutoff := time.Date(2026, 12, 13, 13, 0, 0, 123456000, time.FixedZone("CET", 3600))
	if _, err := d.Exec(`INSERT INTO network_metrics (host_id, service_name, collected_at) VALUES
		('h1', 'before', '2026-12-13 12:00:00.123455999'),
		('h1', 'cutoff', '2026-12-13 12:00:00.123456000')`); err != nil {
		t.Fatal(err)
	}
	if deleted, err := pruneNetworkMetrics(d, cutoff); err != nil || deleted != 1 {
		t.Fatalf("deleted = %d, err = %v; want 1", deleted, err)
	}
	if n := count(t, d, `SELECT COUNT(*) FROM network_metrics WHERE service_name = 'cutoff'`); n != 1 {
		t.Fatal("sample at cutoff was deleted")
	}
}

func TestStoreNetworkMetricsKeepsTrafficWhenSpeedIsUnknown(t *testing.T) {
	d := openFresh(t)
	link := &parser.NetworkLink{State: 1, Speed: -1, Duplex: -1}
	link.Download.Bytes.Total = 12345
	link.Upload.Bytes.Total = 54321
	service := &parser.Service{Name: "eth0", Type: 8, Link: link}
	if err := StoreNetworkMetrics(d, "h1", service); err != nil {
		t.Fatal(err)
	}
	var speed, rx, tx int64
	if err := d.QueryRow(`SELECT link_speed, download_bytes_total, upload_bytes_total FROM network_metrics`).Scan(&speed, &rx, &tx); err != nil {
		t.Fatal(err)
	}
	if speed != 0 || rx != 12345 || tx != 54321 {
		t.Fatalf("stored speed/rx/tx = %d/%d/%d, want 0/12345/54321", speed, rx, tx)
	}
}
