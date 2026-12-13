// Package db - storage.go contains functions for storing Monit data in the database.
//
// This file provides functions to:
// - Store host information
// - Store service status
// - Store time-series metrics
// - Store events
package db

import (
	"database/sql" // SQL database interface
	"fmt"          // Formatted I/O
	"log"          // Logging
	"strings"      // Path prefix checks
	"time"         // Time operations

	"github.com/ocochard/cmonit/internal/parser" // Our XML parser
)

// debugMode controls whether DEBUG log messages are output.
// Set via SetDebugMode() from the main package.
var debugMode bool

// SetDebugMode enables or disables debug logging in the db package.
func SetDebugMode(enabled bool) {
	debugMode = enabled
}

// queryer is satisfied by both *sql.DB and *sql.Tx, letting the Store*
// helpers below run either standalone or as part of a caller-managed
// transaction (see StoreMonitStatus) without duplicating each function.
type queryer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
	QueryRow(query string, args ...interface{}) *sql.Row
	Query(query string, args ...interface{}) (*sql.Rows, error)
}

// lastSeenFormat is how hosts.last_seen is stored: UTC text that SQLite's
// date functions parse. A time.Time written by the driver becomes Go's
// String() form ("... +0000 UTC m=+123.4"), which strftime() turns into NULL,
// so everything computed from it (availability, DeleteHost, the M/Monit
// summary) silently failed.
const lastSeenFormat = "2006-01-02 15:04:05"

// StoreHost saves or updates a host record in the database.
//
// This function is called every time we receive status data from a Monit agent.
// If the host already exists (matched by ID), it updates the record.
// If it's a new host, it creates a new record.
//
// Additionally, this function detects Monit restarts by tracking monit_uptime.
// When uptime decreases (new < old), it creates an event in the events table.
//
// Parameters:
//   - db: Database connection (from InitDB)
//   - server: Server information from parsed XML
//   - platform: Platform information (OS, hardware specs)
//   - systemService: System service with uptime/boottime (can be nil)
//
// Returns:
//   - error: nil if successful, error describing problem if failed
//
// How it works:
// 1. Query previous monit_uptime (if host exists)
// 2. Use INSERT ... ON CONFLICT DO UPDATE to upsert the host (preserves child records)
// 3. Update last_seen to current time
// 4. Preserve created_at and description for existing hosts
// 5. Compare old vs new monit_uptime to detect restarts
// 6. Create event if restart is detected
//
// Thread-safety: Safe to call from multiple goroutines (database/sql handles locking)
func StoreHost(db queryer, server *parser.Server, platform *parser.Platform, systemService *parser.Service) error {
	// Generate an ID if Monit doesn't provide one
	//
	// Monit only sends an <id> field if "set idfile" is configured.
	// If no ID is provided, we generate one using hostname + incarnation.
	// This ensures each Monit instance gets a unique, stable ID.
	//
	// Why use hostname + incarnation?
	// - hostname: identifies the machine
	// - incarnation: timestamp when Monit started
	// - Together they create a unique ID that stays same across status updates
	//   but changes if Monit restarts or hostname changes
	hostID := server.ID
	if hostID == "" {
		// Generate ID from hostname (use incarnation as suffix to ensure uniqueness)
		// Example: "webserver-01-1763842004"
		hostID = fmt.Sprintf("%s-%d", server.LocalHostname, server.Incarnation)
		log.Printf("[INFO] Generated host ID: %s (no idfile configured in Monit)", hostID)
	}

	// Query the previous monit_uptime to detect restarts
	// If the new uptime is less than the old uptime, Monit restarted
	var oldMonitUptime sql.NullInt64
	err := db.QueryRow("SELECT monit_uptime FROM hosts WHERE id = ?", hostID).Scan(&oldMonitUptime)
	if err != nil && err != sql.ErrNoRows {
		log.Printf("[WARN] Failed to query previous monit_uptime for %s: %v", hostID, err)
	}

	// SQL query to insert or update the host record
	//
	// INSERT OR REPLACE is SQLite's "upsert" operation:
	// - If a row with this ID exists: replace it (update)
	// - If no row with this ID exists: insert new row
	//
	// The COALESCE trick preserves created_at:
	// - If host exists: use its existing created_at (from subquery)
	// - If host is new: use the current timestamp (?)
	//
	// Why preserve created_at?
	// - It tells us when we first discovered this host
	// - last_seen tells us when we last heard from it
	// - Together they show: "Known since X, last contact Y"
	const query = `
		INSERT INTO hosts (
			id,
			hostname,
			incarnation,
			version,
			http_address,
			http_port,
			http_ssl,
			http_username,
			http_password,
			os_name,
			os_release,
			os_version,
			machine,
			cpu_count,
			total_memory,
			total_swap,
			system_uptime,
			boottime,
			monit_uptime,
			poll_interval,
			last_seen,
			created_at,
			description
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		)
		ON CONFLICT(id) DO UPDATE SET
			hostname = excluded.hostname,
			incarnation = excluded.incarnation,
			version = excluded.version,
			http_address = excluded.http_address,
			http_port = excluded.http_port,
			http_ssl = excluded.http_ssl,
			http_username = excluded.http_username,
			http_password = excluded.http_password,
			os_name = excluded.os_name,
			os_release = excluded.os_release,
			os_version = excluded.os_version,
			machine = excluded.machine,
			cpu_count = excluded.cpu_count,
			total_memory = excluded.total_memory,
			total_swap = excluded.total_swap,
			system_uptime = excluded.system_uptime,
			boottime = excluded.boottime,
			monit_uptime = excluded.monit_uptime,
			poll_interval = excluded.poll_interval,
			last_seen = excluded.last_seen
			-- created_at and description are preserved (not updated)
	`

	// Get the current time
	// time.Now() returns the current moment as a time.Time
	// We'll use this for last_seen and created_at
	now := time.Now()

	// Extract system uptime and boottime if available
	// These fields are in the system service (type 5)
	var systemUptime *int64
	var boottime *int64
	if systemService != nil && systemService.Type == 5 {
		if systemService.Uptime != nil {
			systemUptime = systemService.Uptime
		}
		if systemService.Boottime != nil {
			boottime = systemService.Boottime
		}
	}

	// Execute the SQL query
	//
	// db.Exec() runs a query that doesn't return rows (INSERT, UPDATE, DELETE)
	//
	// The ? placeholders are replaced with the values in order.
	// Platform information is from the platform parameter.
	// System uptime/boottime is from the system service (type 5) if available.
	//
	// Why use placeholders instead of string formatting?
	// - Prevents SQL injection attacks
	// - Handles special characters correctly
	// - Easier to read and maintain
	//
	// Returns:
	//   - sql.Result: contains info like rows affected, last insert ID
	//   - error: nil if successful, error if failed
	//
	// We use _ to ignore the Result (we don't need it)
	//
	// For new hosts: all fields are inserted with their values, created_at = now
	// For existing hosts: fields are updated via ON CONFLICT, created_at and description preserved
	_, err = db.Exec(
		query,
		hostID,
		server.LocalHostname,
		server.Incarnation,
		server.Version,
		server.HTTPD.Address,
		server.HTTPD.Port,
		server.HTTPD.SSL,
		server.Credentials.Username,
		server.Credentials.Password,
		platform.Name,
		platform.Release,
		platform.Version,
		platform.Machine,
		platform.CPU,
		platform.Memory,
		platform.Swap,
		systemUptime,
		boottime,
		server.Uptime,
		server.Poll,
		now.UTC().Format(lastSeenFormat),
		now, // created_at for new hosts
		"",  // description for new hosts (empty)
	)

	// Check if the query failed
	if err != nil {
		// Log the error with context
		// log.Printf() writes to stderr with timestamp
		// %s formats a string, %v formats any value
		log.Printf("[ERROR] Failed to store host %s: %v", server.LocalHostname, err)

		// Return the error to the caller
		// fmt.Errorf() creates a formatted error message
		// %w wraps the original error (preserves error chain)
		return fmt.Errorf("failed to store host: %w", err)
	}

	// Check if Monit restarted by comparing uptime values
	// If the new uptime is less than the old uptime, Monit was restarted
	if oldMonitUptime.Valid && oldMonitUptime.Int64 > 0 {
		// Old uptime exists and was non-zero (Monit was running)
		// Check if new uptime is less than old (restart detected)
		if server.Uptime < oldMonitUptime.Int64 {
			// Monit restarted! Create an event
			log.Printf("[INFO] Detected Monit restart on %s (old uptime: %d, new uptime: %d)",
				server.LocalHostname, oldMonitUptime.Int64, server.Uptime)

			// Create restart event
			// Event type 0x40000 = Heartbeat (closest match for daemon restart)
			eventErr := StoreEvent(db, hostID, server.LocalHostname,
				0x40000, // Heartbeat event type
				fmt.Sprintf("Monit daemon restarted (uptime reset from %d to %d seconds)",
					oldMonitUptime.Int64, server.Uptime))
			if eventErr != nil {
				log.Printf("[WARN] Failed to create restart event for %s: %v", server.LocalHostname, eventErr)
			}
		}
	}

	// Success!
	// Log for debugging (helps track what's happening)
	if debugMode {
		log.Printf("[DEBUG] Stored host: %s (ID: %s, Monit uptime: %d)", server.LocalHostname, hostID, server.Uptime)
	}

	// Record host availability for time-series graphing
	// This tracks the heartbeat - every successful data reception is recorded
	err = RecordHostAvailability(db, hostID, now.Unix(), int64(server.Poll))
	if err != nil {
		log.Printf("[WARN] Failed to record availability for %s: %v", hostID, err)
		// Don't fail the whole operation if availability recording fails
	}

	// Return nil (no error)
	return nil
}

// StoreEvent creates an event record in the events table.
//
// Events track significant state changes: service failures, recoveries,
// Monit daemon restarts, etc. These are used for alerting and audit trails.
//
// Parameters:
//   - db: Database connection
//   - hostID: The host this event is for
//   - serviceName: The service name (or hostname for daemon events)
//   - eventType: Monit event type code (e.g., 0x40000 for Heartbeat)
//   - message: Human-readable description of the event
//
// Returns:
//   - error: nil if successful, error if failed
//
// Example usage:
//
//	StoreEvent(db, "host123", "nginx", 0x20, "Connection failed")
//	StoreEvent(db, "host123", "webserver", 0x40000, "Monit daemon restarted")
func StoreEvent(db queryer, hostID, serviceName string, eventType int, message string) error {
	const query = `
		INSERT INTO events (
			host_id,
			service_name,
			event_type,
			message,
			created_at
		) VALUES (?, ?, ?, ?, ?)
	`

	now := time.Now()

	_, err := db.Exec(query, hostID, serviceName, eventType, message, now)
	if err != nil {
		log.Printf("[ERROR] Failed to store event for %s/%s: %v", hostID, serviceName, err)
		return fmt.Errorf("failed to store event: %w", err)
	}

	log.Printf("[INFO] Created event: %s/%s - %s", hostID, serviceName, message)
	return nil
}

// RecordHostAvailability records a host availability data point for time-series graphing.
//
// This function is called every time we receive data from a Monit agent, creating
// a time-series record of host health. The status is determined by comparing
// the time since last contact with the poll interval:
//   - green: last_seen < poll_interval * 2 (healthy, reporting on time)
//   - yellow: last_seen between poll_interval * 2 and * 4 (warning, delayed)
//   - red: last_seen > poll_interval * 4 (offline, not reporting)
//
// Parameters:
//   - db: Database connection
//   - hostID: The host identifier
//   - timestamp: Unix timestamp of this data point
//   - pollInterval: The Monit poll interval in seconds
//
// Returns:
//   - error: nil if successful, error if failed
//
// Example usage:
//
//	RecordHostAvailability(db, "host123", time.Now().Unix(), 60)
func RecordHostAvailability(db queryer, hostID string, timestamp int64, pollInterval int64) error {
	// Get the last_seen time from the hosts table to check connectivity
	var lastSeen int64
	err := db.QueryRow("SELECT CAST(strftime('%s', last_seen) AS INTEGER) FROM hosts WHERE id = ?", hostID).Scan(&lastSeen)
	if err != nil {
		return fmt.Errorf("failed to get host last_seen: %w", err)
	}

	// Calculate seconds since last contact
	now := time.Now().Unix()
	secondsSinceLastSeen := now - lastSeen

	var status string

	// First check if host is offline (no recent contact)
	// Red = offline (more than 4x poll interval)
	if secondsSinceLastSeen >= (pollInterval * 4) {
		status = "red"
	} else {
		// Host is online, now check service health statuses
		// Query all services for this host and check their status values
		var serviceCount int
		var nonZeroStatusCount int

		err = db.QueryRow(`
			SELECT
				COUNT(*) as total,
				COUNT(CASE WHEN status != 0 THEN 1 END) as non_zero
			FROM services
			WHERE host_id = ?
		`, hostID).Scan(&serviceCount, &nonZeroStatusCount)

		if err != nil {
			return fmt.Errorf("failed to query service statuses: %w", err)
		}

		// Determine overall health status based on service statuses
		// Green = all services healthy (status=0)
		// Yellow = at least one service has a warning/error (status!=0)
		if serviceCount == 0 {
			// No services found, use connectivity-based status
			if secondsSinceLastSeen < (pollInterval * 2) {
				status = "green"
			} else {
				status = "yellow"
			}
		} else if nonZeroStatusCount > 0 {
			// At least one service has a non-zero status (warning or error)
			status = "yellow"
		} else {
			// All services are healthy (status=0)
			status = "green"
		}
	}

	// Insert availability record
	const query = `
		INSERT INTO host_availability (
			host_id,
			timestamp,
			status,
			last_seen,
			poll_interval
		) VALUES (?, ?, ?, ?, ?)
	`

	_, err = db.Exec(query, hostID, timestamp, status, lastSeen, pollInterval)
	if err != nil {
		return fmt.Errorf("failed to record host availability: %w", err)
	}

	if debugMode {
		log.Printf("[DEBUG] Recorded availability for %s: status=%s, last_seen=%d, poll_interval=%d",
			hostID, status, lastSeen, pollInterval)
	}

	return nil
}

// RecordAvailabilityForAllHosts records availability status for all hosts in the database.
//
// This function is called periodically (every 60 seconds) by the background job
// in main.go. It ensures we continue recording availability data even when hosts
// are not actively sending updates (e.g., when they're offline).
//
// For each host in the database, this function:
// 1. Retrieves the host's last_seen and poll_interval
// 2. Calculates the current availability status (green/yellow/red)
// 3. Records a new availability data point
//
// This creates a complete time-series of availability, including periods when
// hosts are offline and not sending data.
//
// Parameters:
//   - db: Database connection
//
// Returns:
//   - error: nil if successful, error if failed
//
// Example status calculation:
//   - Host last seen 30 seconds ago, poll=60s  -> green (30 < 120)
//   - Host last seen 150 seconds ago, poll=60s -> yellow (120 <= 150 < 240)
//   - Host last seen 300 seconds ago, poll=60s -> red (300 >= 240)
func RecordAvailabilityForAllHosts(db *sql.DB) error {
	// Query all hosts with their poll intervals
	const query = `
		SELECT id, poll_interval
		FROM hosts
		WHERE poll_interval > 0
	`

	rows, err := db.Query(query)
	if err != nil {
		return fmt.Errorf("failed to query hosts: %w", err)
	}
	defer rows.Close()

	// Get current timestamp
	now := time.Now().Unix()

	// Counter for successfully recorded hosts
	recordedCount := 0
	errorCount := 0

	type pollTarget struct {
		id       string
		interval int64
	}
	var targets []pollTarget
	for rows.Next() {
		var target pollTarget
		if err := rows.Scan(&target.id, &target.interval); err != nil {
			log.Printf("[WARN] Failed to scan host row: %v", err)
			errorCount++
			continue
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("error iterating hosts: %w", err)
	}

	// Exhaust the cursor before issuing queries on the single-connection pool.
	for _, target := range targets {
		if err := RecordHostAvailability(db, target.id, now, target.interval); err != nil {
			log.Printf("[WARN] Failed to record availability for host %s: %v", target.id, err)
			errorCount++
			continue
		}

		recordedCount++
	}

	if debugMode {
		log.Printf("[DEBUG] Recorded availability for %d hosts (%d errors)", recordedCount, errorCount)
	}

	return nil
}

// PruneOldData deletes metrics and events older than retentionDays.
//
// metrics/events are append-only time-series tables; without pruning they
// grow without bound. Called periodically from a background goroutine
// (see main.go), not on every write, since it's a bulk operation.
//
// retentionDays <= 0 is treated as the default (30 days) rather than
// disabling pruning, since 0 would otherwise delete everything.
func PruneOldData(db *sql.DB, retentionDays int) error {
	if retentionDays <= 0 {
		retentionDays = 30
	}

	cutoff := time.Now().AddDate(0, 0, -retentionDays)

	metricsDeleted, err := pruneMetrics(db, cutoff.Unix())
	if err != nil {
		return fmt.Errorf("failed to prune metrics: %w", err)
	}

	eventsResult, err := db.Exec("DELETE FROM events WHERE created_at < ?", cutoff)
	if err != nil {
		return fmt.Errorf("failed to prune events: %w", err)
	}

	if _, err := db.Exec("DELETE FROM host_availability WHERE timestamp < ?", cutoff.Unix()); err != nil {
		return fmt.Errorf("failed to prune host_availability: %w", err)
	}

	if _, err := db.Exec("DELETE FROM alert_log WHERE created_at < ?", cutoff); err != nil {
		return fmt.Errorf("failed to prune alert_log: %w", err)
	}

	networkDeleted, err := pruneNetworkMetrics(db, cutoff)
	if err != nil {
		return fmt.Errorf("failed to prune network_metrics: %w", err)
	}

	if debugMode {
		eventsDeleted, _ := eventsResult.RowsAffected()
		log.Printf("[DEBUG] Pruned %d metrics rows, %d network_metrics rows and %d events rows older than %s", metricsDeleted, networkDeleted, eventsDeleted, cutoff.Format(time.RFC3339))
	}

	return nil
}

// pruneMetrics deletes points older than cutoff (unix seconds), series by
// series: the table has no time index, and each per-series delete is a range
// on the primary key. Series left without points are removed (they are
// recreated if the metric is reported again).
func pruneMetrics(db *sql.DB, cutoff int64) (int64, error) {
	rows, err := db.Query(`SELECT id FROM metric_series`)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	var deleted int64
	for _, id := range ids {
		res, err := db.Exec(`DELETE FROM metrics WHERE series_id = ? AND ts < ?`, id, cutoff)
		if err != nil {
			return deleted, err
		}
		n, _ := res.RowsAffected()
		deleted += n
		if n > 0 {
			_, err := db.Exec(`DELETE FROM metric_series WHERE id = ?
				AND NOT EXISTS (SELECT 1 FROM metrics WHERE series_id = metric_series.id)`, id)
			if err != nil {
				return deleted, err
			}
		}
	}
	return deleted, nil
}

// StoreService saves or updates a service record in the database.
//
// This function stores the current status of a monitored service.
// Services are things like: system stats, processes, files, etc.
//
// Parameters:
//   - db: Database connection
//   - hostID: The ID of the host this service belongs to
//   - service: Service information from parsed XML
//
// Returns:
//   - error: nil if successful, error if failed
//
// Note: This only stores the service status, not the metrics.
// Metrics (CPU%, memory%, etc.) are stored separately in StoreMetrics.
func StoreService(db queryer, hostID string, service *parser.Service) error {
	// SQL query to insert or update the service record
	//
	// INSERT ... ON CONFLICT DO UPDATE:
	// - If (host_id, name) exists: update the row in-place
	// - If (host_id, name) doesn't exist: insert new row
	//
	// Why UNIQUE(host_id, name)?
	// - Each host can have a service named "nginx"
	// - Different hosts can have different "nginx" services
	// - Same host can't have two services with the same name
	const query = `
		INSERT INTO services (
			host_id,
			name,
			type,
			status,
			monitor,
			pid,
			cpu_percent,
			memory_percent,
			memory_kb,
			collected_at,
			last_seen
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(host_id, name) DO UPDATE SET
			type = excluded.type,
			status = excluded.status,
			monitor = excluded.monitor,
			pid = excluded.pid,
			cpu_percent = excluded.cpu_percent,
			memory_percent = excluded.memory_percent,
			memory_kb = excluded.memory_kb,
			collected_at = excluded.collected_at,
			last_seen = excluded.last_seen
	`

	// Get the collection timestamp from the service
	// service.GetCollectedTime() converts the Unix timestamp to time.Time
	// This is when Monit collected the data (not when we received it)
	collectedAt := service.GetCollectedTime()

	// Current time for last_seen
	now := time.Now()

	// Extract process metrics if this is a process service (type 3)
	var pid *int
	var cpuPercent *float64
	var memoryPercent *float64
	var memoryKB *int64
	if service.Type == 3 {
		pid = service.PID
		if service.CPU != nil {
			cpuPercent = &service.CPU.PercentTotal
		}
		if service.Memory != nil {
			memoryPercent = &service.Memory.PercentTotal
			memoryKB = &service.Memory.KilobyteTotal
		}
	}

	// Execute the query
	_, err := db.Exec(
		query,
		hostID,          // Which host this service belongs to
		service.Name,    // Service name (e.g., "nginx", "system", "sshd")
		service.Type,    // Service type (0-8, see parser.Service docs)
		service.Status,  // Current status (0=OK, 1=failed, etc.)
		service.Monitor, // Monitor bitmask (0=off, 1=on, 2=init, 4=waiting; may be OR-combined)
		pid,             // Process ID (for process services)
		cpuPercent,      // CPU usage % (for process services)
		memoryPercent,   // Memory usage % (for process services)
		memoryKB,        // Memory usage in KB (for process services)
		collectedAt,     // When Monit collected this data
		now,             // When we received/processed it
	)

	if err != nil {
		log.Printf("[ERROR] Failed to store service %s/%s: %v", hostID, service.Name, err)
		return fmt.Errorf("failed to store service: %w", err)
	}

	if debugMode {
		log.Printf("[DEBUG] Stored service: %s/%s (type %d, status %d)",
			hostID, service.Name, service.Type, service.Status)
	}

	return nil
}

// StoreMetric stores a single metric data point in the time-series table.
//
// Metrics are numeric values that change over time: CPU%, memory%, load, etc.
// We store these in a separate table so we can graph them later.
//
// Parameters:
//   - db: Database connection
//   - hostID: Which host this metric is from
//   - serviceName: Which service this metric is for
//   - metricType: Category (e.g., "cpu", "memory", "load")
//   - metricName: Specific metric (e.g., "user", "system", "percent")
//   - value: The numeric value
//   - collectedAt: When this data point was collected
//
// Returns:
//   - error: nil if successful, error if failed
//
// Example usage:
//
//	StoreMetric(db, "host123", "system", "cpu", "user", 25.5, time.Now())
//	StoreMetric(db, "host123", "system", "memory", "percent", 45.2, time.Now())
func StoreMetric(db queryer, hostID, serviceName, metricType, metricName string, value float64, collectedAt time.Time) error {
	// The series row is created on first use; a second point in the same
	// second replaces the first (the primary key is series_id, ts).
	const insertSeries = `
		INSERT OR IGNORE INTO metric_series (host_id, service_name, metric_type, metric_name)
		VALUES (?, ?, ?, ?)
	`
	const insertPoint = `
		INSERT OR REPLACE INTO metrics (series_id, ts, value)
		VALUES ((SELECT id FROM metric_series
		         WHERE host_id = ? AND service_name = ? AND metric_type = ? AND metric_name = ?), ?, ?)
	`

	if _, err := db.Exec(insertSeries, hostID, serviceName, metricType, metricName); err != nil {
		return fmt.Errorf("failed to store metric series: %w", err)
	}
	if _, err := db.Exec(insertPoint, hostID, serviceName, metricType, metricName, collectedAt.Unix(), value); err != nil {
		return fmt.Errorf("failed to store metric: %w", err)
	}

	const upsertLatest = `
		INSERT INTO latest_metrics (
			host_id, service_name, metric_type, metric_name, value, collected_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(host_id, service_name, metric_type, metric_name) DO UPDATE SET
			value = excluded.value,
			collected_at = excluded.collected_at
		WHERE excluded.collected_at >= latest_metrics.collected_at
	`
	if _, err := db.Exec(upsertLatest, hostID, serviceName, metricType, metricName, value, collectedAt); err != nil {
		return fmt.Errorf("failed to update latest_metrics: %w", err)
	}

	// Success - don't log individual metrics (too verbose)
	// We'll log summary statistics instead
	return nil
}

// StoreSystemMetrics extracts and stores all metrics from a system service.
//
// System services (type 5) contain lots of metrics:
// - Load average (3 values)
// - CPU usage (user, system, nice, wait)
// - Memory usage (percent, kilobytes)
// - Swap usage (percent, kilobytes)
//
// This function extracts all these metrics and stores them individually
// so we can graph them later.
//
// Parameters:
//   - db: Database connection
//   - hostID: Which host these metrics are from
//   - service: The system service containing the metrics
//
// Returns:
//   - error: nil if all metrics stored successfully, error if any failed
func StoreSystemMetrics(db queryer, hostID string, service *parser.Service) error {
	// Check if this is actually a system service
	if service.Type != 5 {
		// Not a system service, nothing to do
		return nil
	}

	// Check if system metrics are present
	if service.System == nil {
		// No system metrics in this service (shouldn't happen for type 5, but be safe)
		return nil
	}

	// Get the collection timestamp
	// This is when Monit measured these values
	collectedAt := service.GetCollectedTime()

	// Store load average metrics
	//
	// Load average is the average number of processes in the run queue.
	// Three values represent different time windows: 1min, 5min, 15min.
	//
	// Why store all three?
	// - Shows trends: sudden spike vs. sustained load
	// - 1min: very responsive to changes
	// - 5min: recent trend
	// - 15min: longer-term trend
	err := StoreMetric(db, hostID, service.Name, "load", "avg01", service.System.Load.Avg01, collectedAt)
	if err != nil {
		return err
	}

	err = StoreMetric(db, hostID, service.Name, "load", "avg05", service.System.Load.Avg05, collectedAt)
	if err != nil {
		return err
	}

	err = StoreMetric(db, hostID, service.Name, "load", "avg15", service.System.Load.Avg15, collectedAt)
	if err != nil {
		return err
	}

	// Store CPU usage metrics
	//
	// CPU time is divided into categories:
	// - user: time running user processes (applications)
	// - system: time running kernel code (OS operations)
	// - nice: time running low-priority processes
	// - wait: time waiting for I/O (disk, network)
	//
	// These percentages add up to 100% (all CPU time)
	err = StoreMetric(db, hostID, service.Name, "cpu", "user", service.System.CPU.User, collectedAt)
	if err != nil {
		return err
	}

	err = StoreMetric(db, hostID, service.Name, "cpu", "system", service.System.CPU.System, collectedAt)
	if err != nil {
		return err
	}

	err = StoreMetric(db, hostID, service.Name, "cpu", "nice", service.System.CPU.Nice, collectedAt)
	if err != nil {
		return err
	}

	err = StoreMetric(db, hostID, service.Name, "cpu", "wait", service.System.CPU.Wait, collectedAt)
	if err != nil {
		return err
	}

	// Store memory usage metrics
	//
	// We store both percentage and absolute values:
	// - percent: easy to understand (45% used)
	// - kilobyte: exact amount (useful for capacity planning)
	err = StoreMetric(db, hostID, service.Name, "memory", "percent", service.System.Memory.Percent, collectedAt)
	if err != nil {
		return err
	}

	err = StoreMetric(db, hostID, service.Name, "memory", "kilobyte", float64(service.System.Memory.Kilobyte), collectedAt)
	if err != nil {
		return err
	}

	// Store swap usage metrics
	//
	// Swap is disk space used as "virtual memory" when RAM is full.
	// High swap usage indicates insufficient RAM.
	err = StoreMetric(db, hostID, service.Name, "swap", "percent", service.System.Swap.Percent, collectedAt)
	if err != nil {
		return err
	}

	err = StoreMetric(db, hostID, service.Name, "swap", "kilobyte", float64(service.System.Swap.Kilobyte), collectedAt)
	if err != nil {
		return err
	}

	// All metrics stored successfully!
	if debugMode {
		log.Printf("[DEBUG] Stored %d system metrics for %s/%s", 12, hostID, service.Name)
	}
	return nil
}

// StoreProcessMetrics extracts and stores metrics from a process service.
//
// Process services (type 3) contain:
// - Memory usage (percent, kilobytes)
// - CPU usage (percent)
//
// Parameters:
//   - db: Database connection
//   - hostID: Which host this process is on
//   - service: The process service containing the metrics
//
// Returns:
//   - error: nil if successful, error if failed
func StoreProcessMetrics(db queryer, hostID string, service *parser.Service) error {
	// Check if this is a process service
	if service.Type != 3 {
		return nil
	}

	// Get collection timestamp
	collectedAt := service.GetCollectedTime()

	// Store memory metrics (if present)
	//
	// We check if Memory is nil because:
	// - Process might have just started (no stats yet)
	// - Process might have terminated
	// - Stats collection might have failed
	//
	// nil check prevents panic (accessing fields on nil pointer crashes)
	if service.Memory != nil {
		// Store memory percentage
		// How much of total system RAM this process uses
		err := StoreMetric(db, hostID, service.Name, "process_memory", "percent",
			service.Memory.Percent, collectedAt)
		if err != nil {
			return err
		}

		// Store memory in kilobytes
		// Absolute amount of RAM this process uses
		err = StoreMetric(db, hostID, service.Name, "process_memory", "kilobyte",
			float64(service.Memory.Kilobyte), collectedAt)
		if err != nil {
			return err
		}

		// Store total memory (process + children)
		// Useful for parent processes like nginx master -> workers
		err = StoreMetric(db, hostID, service.Name, "process_memory", "total_percent",
			service.Memory.PercentTotal, collectedAt)
		if err != nil {
			return err
		}
	}

	// Store CPU metrics (if present)
	if service.CPU != nil {
		// Store CPU percentage
		// How much CPU time this process is using
		// 100% = using 1 full CPU core
		// 200% = using 2 full CPU cores (multi-threaded)
		err := StoreMetric(db, hostID, service.Name, "process_cpu", "percent",
			service.CPU.Percent, collectedAt)
		if err != nil {
			return err
		}

		// Store total CPU (process + children)
		err = StoreMetric(db, hostID, service.Name, "process_cpu", "total_percent",
			service.CPU.PercentTotal, collectedAt)
		if err != nil {
			return err
		}
	}

	if debugMode {
		log.Printf("[DEBUG] Stored process metrics for %s/%s", hostID, service.Name)
	}
	return nil
}

// StoreMonitStatus processes a complete Monit status update and stores all data.
//
// This is the main function that:
// 1. Stores the host information
// 2. Stores all services
// 3. Stores all metrics from all services
//
// This function is called from the /collector HTTP handler after parsing the XML.
//
// Parameters:
//   - db: Database connection
//   - status: Complete parsed status from Monit
//
// Returns:
//   - error: nil if everything stored successfully, error if any part failed
//
// StoreHostGroups stores the hostgroups for a given host.
//
// This function:
// 1. Ensures all group names exist in the hostgroups table
// 2. Clears existing group associations for the host
// 3. Creates new associations between the host and its groups
//
// Parameters:
//   - db: Database connection
//   - hostID: The host ID
//   - groupNames: Slice of group names from Monit XML
//
// Returns:
//   - error: nil if successful, error if failed
func StoreHostGroups(db queryer, hostID string, groupNames []string) error {
	if len(groupNames) == 0 {
		// No groups to store, but we should clear any existing associations
		_, err := db.Exec("DELETE FROM host_hostgroups WHERE host_id = ?", hostID)
		if err != nil {
			return fmt.Errorf("failed to clear host groups: %w", err)
		}
		return nil
	}

	// Step 1: Ensure all group names exist in hostgroups table
	// Use INSERT OR IGNORE to add groups if they don't exist
	for _, groupName := range groupNames {
		_, err := db.Exec("INSERT OR IGNORE INTO hostgroups (name) VALUES (?)", groupName)
		if err != nil {
			return fmt.Errorf("failed to insert hostgroup %s: %w", groupName, err)
		}
	}

	// Step 2: Clear existing associations for this host
	_, err := db.Exec("DELETE FROM host_hostgroups WHERE host_id = ?", hostID)
	if err != nil {
		return fmt.Errorf("failed to clear existing host groups: %w", err)
	}

	// Step 3: Create new associations
	for _, groupName := range groupNames {
		// Get the group ID
		var groupID int
		err := db.QueryRow("SELECT id FROM hostgroups WHERE name = ?", groupName).Scan(&groupID)
		if err != nil {
			return fmt.Errorf("failed to get hostgroup ID for %s: %w", groupName, err)
		}

		// Insert the association
		_, err = db.Exec("INSERT INTO host_hostgroups (host_id, hostgroup_id) VALUES (?, ?)", hostID, groupID)
		if err != nil {
			return fmt.Errorf("failed to associate host with group %s: %w", groupName, err)
		}
	}

	return nil
}

// HostIDFor returns the host primary key for a Monit agent: its idfile ID, or
// hostname-incarnation when Monit has no idfile.
func HostIDFor(server *parser.Server) string {
	if server.ID != "" {
		return server.ID
	}
	return fmt.Sprintf("%s-%d", server.LocalHostname, server.Incarnation)
}

func StoreMonitStatus(db *sql.DB, status *parser.MonitStatus) error {
	// Generate host ID (same logic as in StoreHost)
	//
	// We generate the ID here so we can pass it to all storage functions.
	// If Monit provides an ID, use it. Otherwise, generate one from hostname + incarnation.
	hostID := HostIDFor(&status.Server)
	if status.Server.ID == "" {
		log.Printf("[INFO] Generated host ID: %s (no idfile configured in Monit)", hostID)
	}

	// Step 1: Find the system service (type 5) for uptime/boottime
	var systemService *parser.Service
	for i := range status.Services {
		if status.Services[i].Type == 5 {
			systemService = &status.Services[i]
			break
		}
	}

	// All storage for this update happens in one transaction. modernc.org/sqlite
	// (like most SQLite drivers) doesn't abort the whole transaction on a
	// single failed statement, so the existing "log and keep going" error
	// handling below still applies per-service/per-metric; only a failure in
	// StoreHost or the final Commit rolls everything back.
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback() // no-op if Commit succeeds

	// Step 2: Store the host information
	//
	// This creates or updates the host record in the hosts table.
	// The host record contains: ID, hostname, version, incarnation, last_seen,
	// plus platform information (OS, architecture, hardware specs).
	err = StoreHost(tx, &status.Server, &status.Platform, systemService)
	if err != nil {
		// If we can't store the host, don't bother with services/metrics
		return fmt.Errorf("failed to store host: %w", err)
	}

	// Step 2.5: Store host groups
	//
	// Update the hostgroups and host_hostgroups tables with the groups
	// this host belongs to (from <hostgroups><name>...</name></hostgroups>)
	err = StoreHostGroups(tx, hostID, status.HostGroups)
	if err != nil {
		// Log warning but don't fail the entire operation
		log.Printf("[WARN] Failed to store host groups for %s: %v", hostID, err)
	}

	// Step 3: Store all services
	//
	// Loop through each service in the status update.
	// For each service:
	// - Store service status in services table
	// - Extract and store metrics in metrics table

	// Capture current timestamp before storing services
	// We'll use this to identify stale services after the update
	updateTime := time.Now()

	for i := range status.Services {
		service := &status.Services[i]

		// Store service status (use generated hostID)
		err = StoreService(tx, hostID, service)
		if err != nil {
			// Log the error but continue with other services
			// We don't want one bad service to break everything
			log.Printf("[WARN] Failed to store service %s: %v", service.Name, err)
			continue
		}

		// Store metrics based on service type
		switch service.Type {
		case 5: // System service
			err = StoreSystemMetrics(tx, hostID, service)
			if err != nil {
				log.Printf("[WARN] Failed to store system metrics for %s: %v", service.Name, err)
			}

		case 3: // Process service
			err = StoreProcessMetrics(tx, hostID, service)
			if err != nil {
				log.Printf("[WARN] Failed to store process metrics for %s: %v", service.Name, err)
			}
			// Process services can also have Port and Unix socket checks
			err = StoreRemoteHostMetrics(tx, hostID, service)
			if err != nil {
				log.Printf("[WARN] Failed to store remote host metrics for %s: %v", service.Name, err)
			}

		case 4: // Remote host service
			err = StoreRemoteHostMetrics(tx, hostID, service)
			if err != nil {
				log.Printf("[WARN] Failed to store remote host metrics for %s: %v", service.Name, err)
			}

		case 0: // Filesystem service
			err = StoreFilesystemMetrics(tx, hostID, service)
			if err != nil {
				log.Printf("[WARN] Failed to store filesystem metrics for %s: %v", service.Name, err)
			}

		case 2: // File service
			err = StoreFileMetrics(tx, hostID, service)
			if err != nil {
				log.Printf("[WARN] Failed to store file metrics for %s: %v", service.Name, err)
			}

		case 7: // Program service
			err = StoreProgramMetrics(tx, hostID, service)
			if err != nil {
				log.Printf("[WARN] Failed to store program metrics for %s: %v", service.Name, err)
			}

		case 8: // Network interface service
			err = StoreNetworkMetrics(tx, hostID, service)
			if err != nil {
				log.Printf("[WARN] Failed to store network metrics for %s: %v", service.Name, err)
			}
		}
	}

	// Step 4: Clean up stale services
	//
	// Any service for this host that wasn't in the current status report
	// will have an old last_seen timestamp. Delete these stale services.
	// This handles cases where:
	// - A service was removed from Monit configuration
	// - A service was renamed
	// - A monitored process/filesystem was removed
	result, err := tx.Exec(`
		DELETE FROM services
		WHERE host_id = ? AND last_seen < ?
	`, hostID, updateTime)

	if err != nil {
		log.Printf("[WARN] Failed to clean up stale services for %s: %v", hostID, err)
	} else {
		rowsAffected, _ := result.RowsAffected()
		if rowsAffected > 0 {
			log.Printf("[INFO] Removed %d stale service(s) for host %s", rowsAffected, status.Server.LocalHostname)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	// Success!
	log.Printf("[INFO] Stored status for host %s: %d services",
		status.Server.LocalHostname, len(status.Services))

	return nil
}

// StoreFilesystemMetrics stores filesystem service metrics into the database.
//
// This function is called for filesystem services (type 0) to record:
// - Disk space usage (percent, MB used, MB total)
// - Inode usage (percent, used, total)
// - I/O statistics (read/write bytes and operations)
// - Filesystem metadata (type, flags, permissions)
//
// Parameters:
//   - db: Database connection
//   - hostID: Host identifier (from hosts table)
//   - service: Parsed service data from Monit XML
//
// Returns:
//   - error: nil if successful, error describing problem if failed
func StoreFilesystemMetrics(db queryer, hostID string, service *parser.Service) error {
	// Check if this is actually a filesystem service
	if service.Type != 0 {
		// Not a filesystem service, nothing to do
		return nil
	}

	// Check if filesystem metrics are present
	// At least one of the key filesystem fields should be non-nil
	if service.Block == nil {
		// No filesystem metrics in this service (shouldn't happen for type 0, but be safe)
		return nil
	}

	// Get the collection timestamp
	collectedAt := service.GetCollectedTime()

	// Helper function to safely get string value
	getString := func(s *string) string {
		if s != nil {
			return *s
		}
		return ""
	}

	// Helper function to safely get int64 value
	getInt64 := func(i *int64) int64 {
		if i != nil {
			return *i
		}
		return 0
	}

	// Insert filesystem metrics into the database
	//
	// Using INSERT OR REPLACE means:
	// - If this is the first metrics for this filesystem: insert new row
	// - If we already have metrics: this will just insert a new row (time-series data)
	//
	// We store all filesystem data in one row for efficient querying
	query := `
		INSERT INTO filesystem_metrics (
			host_id, service_name, path, fs_type, fs_flags, mode, uid, gid,
			block_percent, block_usage_mb, block_total_mb,
			inode_percent, inode_usage, inode_total,
			read_bytes_total, read_ops_total,
			write_bytes_total, write_ops_total,
			collected_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	// Get UID and GID from the service fields (these might be used for file system too)
	var uid, gid int
	if service.UID != nil {
		uid = *service.UID
	}
	if service.GID != nil {
		gid = *service.GID
	}

	// Prefer explicit <path> from XML. Otherwise infer from the service name:
	// Monit forbids names starting with '/', so agents typically use
	// "check filesystem srv with path /srv" (or "root" for "/").
	fsPath := getString(service.Path)
	if fsPath == "" {
		switch {
		case strings.HasPrefix(service.Name, "/"):
			fsPath = service.Name
		case service.Name == "root":
			fsPath = "/"
		case service.Name != "" && !strings.ContainsAny(service.Name, "/ \t"):
			fsPath = "/" + service.Name
		}
	}

	_, err := db.Exec(query,
		hostID,
		service.Name,
		fsPath,
		getString(service.FSType),
		getString(service.FSFlags),
		getString(service.FSMode),
		uid,
		gid,
		service.Block.Percent,
		service.Block.Usage,
		service.Block.Total,
		service.Inode.Percent,
		service.Inode.Usage,
		service.Inode.Total,
		getInt64(&service.ReadIO.Bytes.Total),
		getInt64(&service.ReadIO.Operations.Total),
		getInt64(&service.WriteIO.Bytes.Total),
		getInt64(&service.WriteIO.Operations.Total),
		collectedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store filesystem metrics: %w", err)
	}

	if debugMode {
		log.Printf("[DEBUG] Stored filesystem metrics for %s/%s (%.1f%% used, %s)",
			hostID, service.Name, service.Block.Percent, getString(service.FSType))
	}

	return nil
}

// StoreNetworkMetrics stores network interface service metrics into the database.
//
// This function is called for network interface services (type 8) to record:
// - Link state (up/down)
// - Link speed (bits per second) and duplex mode
// - Download traffic (packets, bytes, errors - current and total)
// - Upload traffic (packets, bytes, errors - current and total)
//
// Parameters:
//   - db: Database connection
//   - hostID: Host identifier (from hosts table)
//   - service: Parsed service data from Monit XML
//
// Returns:
//   - error: nil if successful, error describing problem if failed
func StoreNetworkMetrics(db queryer, hostID string, service *parser.Service) error {
	// Check if this is actually a network interface service
	if service.Type != 8 {
		// Not a network interface service, nothing to do
		return nil
	}

	// Check if network link metrics are present
	if service.Link == nil {
		// No network metrics in this service (shouldn't happen for type 8, but be safe)
		return nil
	}

	// Get the collection timestamp
	collectedAt := service.GetCollectedTime().UTC().Format(networkCollectedAtFormat)

	// Monit reports a negative speed when link capacity is unknown.
	// Store it as zero so SQLite still accepts the traffic counters.
	linkSpeed := max(service.Link.Speed, 0)

	// Insert network metrics into the database
	//
	// Using INSERT (not INSERT OR REPLACE) because:
	// - Each metric is a new data point in time
	// - We want to keep all historical values for graphing
	// - Time-series data is append-only
	query := `
		INSERT INTO network_metrics (
			host_id, service_name,
			link_state, link_speed, link_duplex,
			download_packets_now, download_packets_total,
			download_bytes_now, download_bytes_total,
			download_errors_now, download_errors_total,
			upload_packets_now, upload_packets_total,
			upload_bytes_now, upload_bytes_total,
			upload_errors_now, upload_errors_total,
			collected_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err := db.Exec(query,
		hostID,
		service.Name,
		service.Link.State,
		linkSpeed,
		service.Link.Duplex,
		service.Link.Download.Packets.Now,
		service.Link.Download.Packets.Total,
		service.Link.Download.Bytes.Now,
		service.Link.Download.Bytes.Total,
		service.Link.Download.Errors.Now,
		service.Link.Download.Errors.Total,
		service.Link.Upload.Packets.Now,
		service.Link.Upload.Packets.Total,
		service.Link.Upload.Bytes.Now,
		service.Link.Upload.Bytes.Total,
		service.Link.Upload.Errors.Now,
		service.Link.Upload.Errors.Total,
		collectedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store network metrics: %w", err)
	}

	if debugMode {
		// Convert speed from bits/sec to Mbps for display
		speedMbps := float64(linkSpeed) / 1000000
		duplexStr := "half-duplex"
		if service.Link.Duplex == 1 {
			duplexStr = "full-duplex"
		}
		log.Printf("[DEBUG] Stored network metrics for %s/%s (%.0f Mbps %s, link %s)",
			hostID, service.Name, speedMbps, duplexStr,
			map[int]string{0: "down", 1: "up"}[service.Link.State])
	}

	return nil
}

// StoreFileMetrics stores file service metrics into the database.
//
// This function captures file-specific monitoring data including:
// - File permissions (mode)
// - Owner/group (UID/GID)
// - File size
// - Hard link count
// - Timestamps (access, change, modify)
// - Checksum and checksum type
//
// Parameters:
//   - db: Database connection
//   - hostID: Host identifier (from hosts table)
//   - service: Parsed service data from Monit XML
//
// Returns:
//   - error: nil if successful, error describing problem if failed
func StoreFileMetrics(db queryer, hostID string, service *parser.Service) error {
	// Check if this is actually a file service
	if service.Type != 2 {
		// Not a file service, nothing to do
		return nil
	}

	// Check if file info is present
	if service.File == nil {
		// No file metrics in this service (shouldn't happen for type 2, but be safe)
		return nil
	}

	// Get the collection timestamp
	collectedAt := service.GetCollectedTime()

	// Insert file metrics into the database
	query := `
		INSERT INTO file_metrics (
			host_id, service_name,
			mode, uid, gid,
			size, hardlink,
			access_time, change_time, modify_time,
			checksum_type, checksum_value,
			collected_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err := db.Exec(query,
		hostID,
		service.Name,
		service.File.Mode,
		service.File.UID,
		service.File.GID,
		service.File.Size,
		service.File.Hardlink,
		service.File.Timestamps.Access,
		service.File.Timestamps.Change,
		service.File.Timestamps.Modify,
		service.File.Checksum.Type,
		service.File.Checksum.Value,
		collectedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store file metrics: %w", err)
	}

	if debugMode {
		log.Printf("[DEBUG] Stored file metrics for %s/%s (mode: %s, size: %d bytes, checksum: %s)",
			hostID, service.Name, service.File.Mode, service.File.Size, service.File.Checksum.Type)
	}

	return nil
}

// StoreProgramMetrics stores program service metrics into the database.
//
// This function captures program status check data including:
// - Program start time
// - Exit status code
// - Program output (stdout/stderr)
//
// Parameters:
//   - db: Database connection
//   - hostID: Host identifier (from hosts table)
//   - service: Parsed service data from Monit XML
//
// Returns:
//   - error: nil if successful, error describing problem if failed
func StoreProgramMetrics(db queryer, hostID string, service *parser.Service) error {
	// Check if this is actually a program service
	if service.Type != 7 {
		// Not a program service, nothing to do
		return nil
	}

	// Check if program info is present
	if service.Program == nil {
		// No program metrics in this service (shouldn't happen for type 7, but be safe)
		return nil
	}

	// Get the collection timestamp
	collectedAt := service.GetCollectedTime()

	// Insert program metrics into the database
	query := `
		INSERT INTO program_metrics (
			host_id, service_name,
			started, exit_status, output,
			collected_at
		) VALUES (?, ?, ?, ?, ?, ?)
	`

	_, err := db.Exec(query,
		hostID,
		service.Name,
		service.Program.Started,
		service.Program.Status,
		service.Program.Output,
		collectedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store program metrics: %w", err)
	}

	if debugMode {
		log.Printf("[DEBUG] Stored program metrics for %s/%s (exit status: %d, started: %d)",
			hostID, service.Name, service.Program.Status, service.Program.Started)
	}

	return nil
}

// StoreRemoteHostMetrics stores remote host service metrics into the database.
//
// This function is called for remote host services (type 4) to record:
// - ICMP ping response times
// - TCP/UDP port connection response times
// - Unix socket connection response times (for process services too)
//
// Parameters:
//   - db: Database connection
//   - hostID: Host identifier (from hosts table)
//   - service: Parsed service data from Monit XML
//
// Returns:
//   - error: nil if successful, error describing problem if failed
func StoreRemoteHostMetrics(db queryer, hostID string, service *parser.Service) error {
	// Check if this is a remote host service (type 4) or process service (type 3)
	// Remote host services (type 4) can have ICMP and Port metrics
	// Process services (type 3) can have Port and Unix socket metrics
	if service.Type != 4 && service.Type != 3 {
		// Not a remote host or process service, nothing to do
		return nil
	}

	// DEBUG: Log service name and type
	if debugMode {
		log.Printf("[DEBUG] StoreRemoteHostMetrics called for %s/%s (type %d)", hostID, service.Name, service.Type)
		log.Printf("[DEBUG]   ICMP: %v, Port: %v, Unix: %v", service.ICMP != nil, service.Port != nil, service.Unix != nil)
		if service.ICMP != nil {
			log.Printf("[DEBUG]   ICMP data: type=%s, responsetime=%.6f", service.ICMP.Type, service.ICMP.ResponseTime)
		}
		if service.Port != nil {
			log.Printf("[DEBUG]   Port data: hostname=%s, port=%d, responsetime=%.6f", service.Port.Hostname, service.Port.PortNumber, service.Port.ResponseTime)
		}
	}

	// Check if any remote host metrics are present
	if service.ICMP == nil && service.Port == nil && service.Unix == nil {
		// No remote host metrics in this service
		if debugMode {
			log.Printf("[DEBUG] No remote host metrics found for %s/%s", hostID, service.Name)
		}
		return nil
	}

	// Get the collection timestamp
	collectedAt := service.GetCollectedTime()

	// Helper function to handle nullable string
	getStringPtr := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}

	// Helper function to handle nullable int
	getIntPtr := func(i int) *int {
		if i == 0 {
			return nil
		}
		return &i
	}

	// Helper function to handle nullable float
	getFloatPtr := func(f float64) *float64 {
		if f == 0.0 {
			return nil
		}
		return &f
	}

	// Prepare variables for INSERT
	var icmpType *string
	var icmpResponseTime *float64
	var portHostname *string
	var portNumber *int
	var portProtocol *string
	var portType *string
	var portResponseTime *float64
	var unixPath *string
	var unixProtocol *string
	var unixResponseTime *float64

	// Extract ICMP metrics if present
	if service.ICMP != nil {
		icmpType = getStringPtr(service.ICMP.Type)
		icmpResponseTime = getFloatPtr(service.ICMP.ResponseTime)
	}

	// Extract Port metrics if present
	if service.Port != nil {
		portHostname = getStringPtr(service.Port.Hostname)
		portNumber = getIntPtr(service.Port.PortNumber)
		portProtocol = getStringPtr(service.Port.Protocol)
		portType = getStringPtr(service.Port.Type)
		portResponseTime = getFloatPtr(service.Port.ResponseTime)
	}

	// Extract Unix socket metrics if present
	if service.Unix != nil {
		unixPath = getStringPtr(service.Unix.Path)
		unixProtocol = getStringPtr(service.Unix.Protocol)
		unixResponseTime = getFloatPtr(service.Unix.ResponseTime)
	}

	// Insert remote host metrics into the database
	//
	// Using INSERT (not INSERT OR REPLACE) because:
	// - Each metric is a new data point in time
	// - We want to keep all historical values for graphing
	// - Time-series data is append-only
	query := `
		INSERT INTO remote_host_metrics (
			host_id, service_name,
			icmp_type, icmp_responsetime,
			port_hostname, port_number, port_protocol, port_type, port_responsetime,
			unix_path, unix_protocol, unix_responsetime,
			collected_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err := db.Exec(query,
		hostID,
		service.Name,
		icmpType,
		icmpResponseTime,
		portHostname,
		portNumber,
		portProtocol,
		portType,
		portResponseTime,
		unixPath,
		unixProtocol,
		unixResponseTime,
		collectedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store remote host metrics: %w", err)
	}

	if debugMode {
		// Build debug message showing which metrics were stored
		var metricsDesc []string
		if service.ICMP != nil {
			metricsDesc = append(metricsDesc, fmt.Sprintf("ICMP %.3fms", service.ICMP.ResponseTime*1000))
		}
		if service.Port != nil {
			metricsDesc = append(metricsDesc, fmt.Sprintf("Port %s:%d %.3fms", service.Port.Hostname, service.Port.PortNumber, service.Port.ResponseTime*1000))
		}
		if service.Unix != nil {
			metricsDesc = append(metricsDesc, fmt.Sprintf("Unix %s %.3fms", service.Unix.Path, service.Unix.ResponseTime*1000))
		}
		log.Printf("[DEBUG] Stored remote host metrics for %s/%s (%s)",
			hostID, service.Name, metricsDesc)
	}

	return nil
}

// DeleteHostStats contains statistics about what was deleted during host deletion
type DeleteHostStats struct {
	Services          int64 // Number of services deleted
	Metrics           int64 // Number of metrics records deleted
	FilesystemMetrics int64 // Number of filesystem metrics deleted
	NetworkMetrics    int64 // Number of network metrics deleted
	FileMetrics       int64 // Number of file metrics deleted
	ProgramMetrics    int64 // Number of program metrics deleted
	RemoteHostMetrics int64 // Number of remote host metrics deleted
	Events            int64 // Number of events deleted
}

// DeleteHost removes a host and all associated data from the database.
//
// This function performs a cascade deletion across all related tables:
// - services
// - metrics
// - filesystem_metrics
// - network_metrics
// - file_metrics
// - program_metrics
// - remote_host_metrics
// - events
// - host_availability (CASCADE DELETE via schema)
// - host_hostgroups (CASCADE DELETE via schema)
// - hosts
//
// Note: As of schema v12, all foreign keys have ON DELETE CASCADE, so manual
// deletion of child records is not strictly necessary for databases created
// with v12+. However, we keep the explicit deletions for:
// 1. Backward compatibility with databases created before v12
// 2. Clear deletion statistics in the return value
// 3. Explicit transaction control for atomicity
//
// For safety, this function will only delete hosts that have been offline
// for more than 1 hour (last_seen >= 3600 seconds ago).
//
// Parameters:
//   - db: Database connection (from InitDB)
//   - hostID: Host identifier to delete
//
// Returns:
//   - *DeleteHostStats: Statistics about deleted records
//   - error: nil if successful, error describing problem if failed
func DeleteHost(db *sql.DB, hostID string) (*DeleteHostStats, error) {
	stats := &DeleteHostStats{}

	// First, check if the host exists and get its last_seen
	// Note: last_seen is stored as DATETIME, convert it to Unix timestamp
	var lastSeen int64
	err := db.QueryRow("SELECT CAST(strftime('%s', last_seen) AS INTEGER) FROM hosts WHERE id = ?", hostID).Scan(&lastSeen)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("host not found: %s", hostID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query host: %w", err)
	}

	// Safety check: only allow deletion if host has been offline for > 1 hour
	now := time.Now().Unix()
	secondsSince := now - lastSeen
	oneHour := int64(3600)

	if secondsSince < oneHour {
		return nil, fmt.Errorf("cannot delete host: host was last seen %d seconds ago (must be offline for > 1 hour)", secondsSince)
	}

	// Begin transaction for atomicity
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback() // Will be no-op if tx.Commit() succeeds

	// Delete services
	result, err := tx.Exec("DELETE FROM services WHERE host_id = ?", hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete services: %w", err)
	}
	stats.Services, _ = result.RowsAffected()

	// Delete metrics
	result, err = tx.Exec(`DELETE FROM metrics WHERE series_id IN (SELECT id FROM metric_series WHERE host_id = ?)`, hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete metrics: %w", err)
	}
	stats.Metrics, _ = result.RowsAffected()

	if _, err = tx.Exec("DELETE FROM metric_series WHERE host_id = ?", hostID); err != nil {
		return nil, fmt.Errorf("failed to delete metric series: %w", err)
	}

	// Delete filesystem_metrics
	result, err = tx.Exec("DELETE FROM filesystem_metrics WHERE host_id = ?", hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete filesystem_metrics: %w", err)
	}
	stats.FilesystemMetrics, _ = result.RowsAffected()

	// Delete network_metrics
	result, err = tx.Exec("DELETE FROM network_metrics WHERE host_id = ?", hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete network_metrics: %w", err)
	}
	stats.NetworkMetrics, _ = result.RowsAffected()

	// Delete file_metrics
	result, err = tx.Exec("DELETE FROM file_metrics WHERE host_id = ?", hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete file_metrics: %w", err)
	}
	stats.FileMetrics, _ = result.RowsAffected()

	// Delete program_metrics
	result, err = tx.Exec("DELETE FROM program_metrics WHERE host_id = ?", hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete program_metrics: %w", err)
	}
	stats.ProgramMetrics, _ = result.RowsAffected()

	// Delete remote_host_metrics
	result, err = tx.Exec("DELETE FROM remote_host_metrics WHERE host_id = ?", hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete remote_host_metrics: %w", err)
	}
	stats.RemoteHostMetrics, _ = result.RowsAffected()

	// Delete events
	result, err = tx.Exec("DELETE FROM events WHERE host_id = ?", hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete events: %w", err)
	}
	stats.Events, _ = result.RowsAffected()

	// Finally, delete the host itself
	result, err = tx.Exec("DELETE FROM hosts WHERE id = ?", hostID)
	if err != nil {
		return nil, fmt.Errorf("failed to delete host: %w", err)
	}
	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return nil, fmt.Errorf("host not found during deletion: %s", hostID)
	}

	// Commit the transaction
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	log.Printf("[INFO] Deleted host %s and all associated data (services: %d, metrics: %d, events: %d)",
		hostID, stats.Services, stats.Metrics, stats.Events)

	return stats, nil
}
