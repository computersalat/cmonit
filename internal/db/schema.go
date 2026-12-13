// Package db provides all database operations for cmonit.
//
// This package handles:
// - Database initialization and schema creation
// - Storing host information from Monit agents
// - Storing service status data
// - Storing time-series metrics
// - Storing events (state changes)
//
// Database Technology: SQLite
// - Embedded database (no separate server needed)
// - File-based (stored in cmonit.db)
// - ACID compliant (Atomicity, Consistency, Isolation, Durability)
// - Perfect for small-to-medium deployments (<100 hosts)
//
// Thread Safety:
// - The database/sql package provides connection pooling
// - Safe to use from multiple goroutines (concurrent HTTP requests)
package db

import (
	// Standard library imports

	"context"
	"database/sql" // SQL database interface (works with any SQL database)
	"database/sql/driver"
	"fmt"  // Formatted I/O
	"log"  // Logging
	"time" // Connection pool lifetime

	"modernc.org/sqlite"
)

// currentSchemaVersion is the current database schema version.
// Increment this when making schema changes that require migration.
const currentSchemaVersion = 21

// SQL schema for the cmonit database
//
// This schema is designed to:
// 1. Store current status of all hosts and services
// 2. Keep historical metrics for graphing
// 3. Record events (state changes)
//
// Why these tables?
// - schema_version: Tracks database schema version for safe migrations
// - hosts: One row per Monit agent
// - services: One row per monitored service (per host)
// - metrics: Time-series data for graphing (many rows per service)
// - events: State changes (service failed, recovered, etc.)
const (
	// createSchemaVersionTable creates the schema_version table
	//
	// This table stores the current database schema version.
	// It prevents issues when updating the schema in future versions.
	//
	// Why schema versioning?
	// - SQLite's "IF NOT EXISTS" doesn't modify existing tables
	// - Adding/removing columns requires ALTER TABLE or recreation
	// - Version tracking allows safe, automated migrations
	//
	// Columns:
	//   - version: Integer version number (e.g., 1, 2, 3...)
	//   - applied_at: When this schema version was applied
	//
	// This table should have exactly one row at all times.
	createSchemaVersionTable = `
	CREATE TABLE IF NOT EXISTS schema_version (
		version INTEGER PRIMARY KEY,
		applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);`
	// createHostsTable creates the hosts table
	//
	// This table stores information about each monitored server/machine.
	// Each server runs a Monit agent that reports to cmonit.
	//
	// Columns:
	//   - id: Unique identifier from Monit (stays same even if hostname changes)
	//   - hostname: Human-readable server name (e.g., "web-server-01")
	//   - incarnation: Unix timestamp when Monit was started (changes on restart)
	//   - version: Monit version string (e.g., "5.35.2")
	//   - http_address: Monit HTTP server address (for remote control)
	//   - http_port: Monit HTTP server port (usually 2812)
	//   - http_ssl: Whether Monit uses HTTPS (0=no, 1=yes)
	//   - http_username: Username for Monit HTTP authentication
	//   - http_password: Password for Monit HTTP authentication
	//   - os_name: Operating system name (FreeBSD, Linux, Darwin, etc.)
	//   - os_release: OS version/release
	//   - os_version: Full OS version string with kernel info
	//   - machine: CPU architecture (amd64, arm64, i386)
	//   - cpu_count: Number of CPU cores
	//   - total_memory: Total RAM in bytes
	//   - total_swap: Total swap space in bytes
	//   - system_uptime: System uptime in seconds
	//   - boottime: Unix timestamp of last boot
	//   - monit_uptime: Monit daemon uptime in seconds (for restart detection)
	//   - poll_interval: Monit's check interval in seconds (for heartbeat health status)
	//   - last_seen: When we last received data from this host
	//   - created_at: When we first saw this host
	//   - description: User-defined HTML description/notes for this host (max 8192 chars)
	//
	// PRIMARY KEY: id must be unique (enforced by SQLite)
	// UNIQUE: hostname must be unique (one entry per server)
	//
	// DEFAULT CURRENT_TIMESTAMP: Automatically sets time fields to "now"
	//
	// The http_* fields allow cmonit to control Monit agents remotely.
	// These are automatically extracted from the Monit XML status.
	createHostsTable = `
	CREATE TABLE IF NOT EXISTS hosts (
		id TEXT PRIMARY KEY,
		hostname TEXT NOT NULL,
		incarnation INTEGER CHECK (incarnation >= 0),
		version TEXT,
		http_address TEXT,
		http_port INTEGER CHECK (http_port > 0 AND http_port <= 65535),
		http_ssl INTEGER DEFAULT 0 CHECK (http_ssl IN (0, 1)),
		http_username TEXT,
		http_password TEXT,
		os_name TEXT,
		os_release TEXT,
		os_version TEXT,
		machine TEXT,
		cpu_count INTEGER CHECK (cpu_count > 0),
		total_memory INTEGER CHECK (total_memory >= 0),
		total_swap INTEGER CHECK (total_swap >= 0),
		system_uptime INTEGER CHECK (system_uptime >= 0),
		boottime INTEGER CHECK (boottime >= 0),
		monit_uptime INTEGER CHECK (monit_uptime >= 0),
		poll_interval INTEGER DEFAULT 30 CHECK (poll_interval > 0),
		last_seen DATETIME DEFAULT CURRENT_TIMESTAMP,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		description TEXT DEFAULT '' CHECK (length(description) <= 8192),
		UNIQUE(hostname)
	);`

	// createServicesTable creates the services table
	//
	// This table stores information about each monitored service.
	// Services are things like: system stats, processes, filesystems, etc.
	//
	// Columns:
	//   - id: Auto-incrementing integer (SQLite generates unique IDs)
	//   - host_id: Which host this service belongs to (foreign key to hosts.id)
	//   - name: Service name (e.g., "nginx", "system", "disk-root")
	//   - type: Service type integer from Monit (0=filesystem, 1=directory, 2=file,
	//           3=process, 4=host, 5=system, 6=fifo, 7=program, 8=net)
	//   - status: Current status (0=running/ok, 1=failed, etc.)
	//   - monitor: Monit monitor-state bitmask (0=off, 1=on, 2=init, 4=waiting;
	//     values may be OR-combined, so valid range is 0..7)
	//   - pid: Process ID (for process services)
	//   - cpu_percent: CPU usage percentage (for process services)
	//   - memory_percent: Memory usage percentage (for process services)
	//   - memory_kb: Memory usage in kilobytes (for process services)
	//   - collected_at: When this status was collected by Monit
	//   - last_seen: When we last received an update for this service
	//
	// INTEGER PRIMARY KEY AUTOINCREMENT: SQLite automatically generates unique IDs
	// FOREIGN KEY: host_id must reference a valid host.id (referential integrity)
	// UNIQUE(host_id, name): Each service name must be unique per host
	//
	// Why AUTOINCREMENT?
	// - We don't have a natural primary key for services
	// - Each service is identified by (host_id, name) combination
	// - AUTOINCREMENT gives us a simple numeric ID for relationships
	createServicesTable = `
	CREATE TABLE IF NOT EXISTS services (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_id TEXT NOT NULL,
		name TEXT NOT NULL,
		type INTEGER CHECK (type >= 0 AND type <= 8),
		status INTEGER CHECK (status >= 0),
		monitor INTEGER CHECK (monitor >= 0 AND monitor <= 7),
		pid INTEGER CHECK (pid > 0),
		cpu_percent REAL CHECK (cpu_percent >= 0),
		memory_percent REAL CHECK (memory_percent >= 0 AND memory_percent <= 100),
		memory_kb INTEGER CHECK (memory_kb >= 0),
		collected_at DATETIME,
		last_seen DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE,
		UNIQUE(host_id, name)
	);`

	// createMetricSeriesTable creates the series dictionary.
	//
	// A series is one (host, service, metric_type, metric_name) combination,
	// for example "web01 / system / cpu / user". There are a few hundred of
	// them, so the long strings are stored once here instead of in every
	// metrics row (that repetition was about 90% of the old table's size).
	createMetricSeriesTable = `
	CREATE TABLE IF NOT EXISTS metric_series (
		id INTEGER PRIMARY KEY,
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		metric_type TEXT NOT NULL,
		metric_name TEXT NOT NULL,
		UNIQUE (host_id, service_name, metric_type, metric_name)
	);`

	// createMetricsTable creates the metrics table (time-series data).
	//
	// This is the largest table: one row per metric per Monit cycle. The
	// primary key is the table itself (WITHOUT ROWID), so a row is about 20
	// bytes and there are no secondary indexes:
	//   - graphs read one series over a time range: a primary key range scan
	//     that already returns the rows in time order
	//   - pruning deletes per series by the same key (see PruneOldData)
	//
	//   - series_id: metric_series.id
	//   - ts: when Monit collected the point, unix seconds
	//   - value: the numeric value
	//
	// A second point with the same (series_id, ts) replaces the first.
	createMetricsTable = `
	CREATE TABLE IF NOT EXISTS metrics (
		series_id INTEGER NOT NULL,
		ts INTEGER NOT NULL,
		value REAL NOT NULL,
		PRIMARY KEY (series_id, ts)
	) WITHOUT ROWID;`

	// createLatestMetricsTable creates a cache of each series' most recent
	// value, upserted on every StoreMetric call.
	//
	// The status page only ever needs the latest cpu/memory value per host -
	// it never reads history. Reading that from `metrics` means scanning
	// every row for the matching metric_type to compute a per-host MAX
	// (SQLite has no skip-scan for grouped MAX), so the query cost grows
	// with the retention window and ingest volume, not with host count.
	// latest_metrics has exactly one row per (host, service, metric_type,
	// metric_name), so reads are O(hosts * services * metric names)
	// regardless of how much history is retained.
	// No backfill from existing metrics history on creation: computing each
	// group's latest row up front means either a full sort of every history
	// row (ROW_NUMBER()/PARTITION BY - measured at several minutes blocking
	// startup on a 13M-row production table under the pure-Go SQLite driver)
	// or as many correlated MAX(collected_at) lookups as there are groups.
	// Instead the table just starts empty; StoreMetric populates each
	// group's row on its next write, which happens within that host's
	// normal poll interval (seconds) - a far smaller and self-resolving gap
	// than blocking every future startup on the full history size.
	createLatestMetricsTable = `
	CREATE TABLE IF NOT EXISTS latest_metrics (
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		metric_type TEXT NOT NULL,
		metric_name TEXT NOT NULL,
		value REAL NOT NULL,
		collected_at DATETIME NOT NULL,
		PRIMARY KEY (host_id, service_name, metric_type, metric_name),
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);`

	// createEventsTable creates the events table
	//
	// Events are state changes: service failed, recovered, started, stopped, etc.
	// These are used for:
	// - Alerting (send email when service fails)
	// - Audit trail (what happened when?)
	// - Debugging (why did this service restart?)
	//
	// Columns:
	//   - id: Auto-incrementing integer
	//   - host_id: Which host this event is from
	//   - service_name: Which service this event is for
	//   - event_type: Type of event (integer from Monit)
	//   - message: Human-readable description
	//   - created_at: When the event occurred
	//
	// Index:
	// - idx_events_time: Fast queries for recent events
	//
	// Events are inserted but rarely updated (append-only table).
	createEventsTable = `
	CREATE TABLE IF NOT EXISTS events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		event_type INTEGER,
		message TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);`

	// createEventsIndex creates indexes for fast event queries
	//
	// We usually query events in reverse chronological order:
	// "Show me the 50 most recent events"
	//
	// idx_events_host also covers "how many events does host X have" (getEventCount),
	// which without it was a full table scan since events has no other index on host_id.
	//
	// DESC means descending order (newest first)
	createEventsIndex = `
	CREATE INDEX IF NOT EXISTS idx_events_time
		ON events(created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_events_host
		ON events(host_id, created_at DESC);`

	// createAlertTables creates the alerting tables.
	//
	// alert_state is the engine's own failed/ok tracking per (host, service); it is
	// independent of services.status so the engine can survive restarts without
	// re-notifying. service_name '' is the host-level (offline) row. Times are unix
	// seconds. Rows are kept after recovery so last_notified can enforce cooldown.
	createAlertTables = `
	CREATE TABLE IF NOT EXISTS alert_channels (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		type TEXT NOT NULL,
		config TEXT NOT NULL DEFAULT '{}',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS alert_rules (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		enabled INTEGER NOT NULL DEFAULT 1,
		trigger TEXT NOT NULL DEFAULT 'service_failure' CHECK (trigger IN ('service_failure', 'host_offline')),
		host_pattern TEXT NOT NULL DEFAULT '*',
		service_pattern TEXT NOT NULL DEFAULT '*',
		service_types TEXT NOT NULL DEFAULT '',
		exclude_host_pattern TEXT NOT NULL DEFAULT '*',
		exclude_service_pattern TEXT NOT NULL DEFAULT '',
		hold_seconds INTEGER NOT NULL DEFAULT 30 CHECK (hold_seconds >= 0),
		cooldown_seconds INTEGER NOT NULL DEFAULT 0 CHECK (cooldown_seconds >= 0),
		notify_recovery INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS alert_rule_channels (
		rule_id INTEGER NOT NULL,
		channel_id INTEGER NOT NULL,
		PRIMARY KEY (rule_id, channel_id),
		FOREIGN KEY (rule_id) REFERENCES alert_rules(id) ON DELETE CASCADE,
		FOREIGN KEY (channel_id) REFERENCES alert_channels(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS alert_state (
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		service_type INTEGER NOT NULL DEFAULT 0,
		failed INTEGER NOT NULL DEFAULT 0,
		since INTEGER NOT NULL DEFAULT 0,
		notified INTEGER NOT NULL DEFAULT 0,
		last_notified INTEGER NOT NULL DEFAULT 0,
		message TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (host_id, service_name),
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS alert_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		rule_id INTEGER,
		channel_id INTEGER,
		host_id TEXT NOT NULL,
		kind TEXT NOT NULL,
		subject TEXT NOT NULL,
		status TEXT NOT NULL,
		error TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_alert_log_time ON alert_log(created_at DESC);`

	// createAlertSilencesTable creates the alert_silences table.
	//
	// A silence suppresses notifications for failures matching the host and
	// service globs until expires_at (unix seconds, 0 = until removed).
	createAlertSilencesTable = `
	CREATE TABLE IF NOT EXISTS alert_silences (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_pattern TEXT NOT NULL DEFAULT '*',
		service_pattern TEXT NOT NULL DEFAULT '*',
		expires_at INTEGER NOT NULL DEFAULT 0,
		reason TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);`

	// createFilesystemMetricsTable creates the filesystem_metrics table
	//
	// This table stores filesystem-specific metrics (disk space, inodes, I/O).
	// Only populated for filesystem services (type 0).
	//
	// Columns:
	//   - id: Auto-incrementing integer
	//   - host_id: Which host this metric is from
	//   - service_name: Filesystem service name
	//   - path: Mount/device path from Monit (or inferred when service name is a path)
	//   - fs_type: Filesystem type (zfs, ext4, xfs, btrfs, etc.)
	//   - fs_flags: Mount flags (ro, rw, noatime, etc.)
	//   - mode: Directory permissions (octal)
	//   - uid: User ID owner
	//   - gid: Group ID owner
	//   - block_percent: % of disk space used
	//   - block_usage_mb: Disk space used (MB)
	//   - block_total_mb: Total disk space (MB)
	//   - inode_percent: % of inodes used
	//   - inode_usage: Number of inodes used
	//   - inode_total: Total number of inodes
	//   - read_bytes_total: Total bytes read since boot
	//   - read_ops_total: Total read operations since boot
	//   - write_bytes_total: Total bytes written since boot
	//   - write_ops_total: Total write operations since boot
	//   - collected_at: When this data was collected
	//
	// This is time-series data like the metrics table, allowing us to
	// track filesystem usage trends over time.
	createFilesystemMetricsTable = `
	CREATE TABLE IF NOT EXISTS filesystem_metrics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		path TEXT,
		fs_type TEXT,
		fs_flags TEXT,
		mode TEXT,
		uid INTEGER CHECK (uid >= 0),
		gid INTEGER CHECK (gid >= 0),
		block_percent REAL CHECK (block_percent >= 0 AND block_percent <= 100),
		block_usage_mb REAL CHECK (block_usage_mb >= 0),
		block_total_mb REAL CHECK (block_total_mb >= 0),
		inode_percent REAL CHECK (inode_percent >= 0 AND inode_percent <= 100),
		inode_usage INTEGER CHECK (inode_usage >= 0),
		inode_total INTEGER CHECK (inode_total >= 0),
		read_bytes_total INTEGER CHECK (read_bytes_total >= 0),
		read_ops_total INTEGER CHECK (read_ops_total >= 0),
		write_bytes_total INTEGER CHECK (write_bytes_total >= 0),
		write_ops_total INTEGER CHECK (write_ops_total >= 0),
		collected_at DATETIME NOT NULL,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);`

	// createFilesystemMetricsIndex creates index for fast filesystem metrics queries
	//
	// Optimizes queries like:
	// "Show me disk space usage for /data on host123 over the last 24 hours"
	createFilesystemMetricsIndex = `
	CREATE INDEX IF NOT EXISTS idx_filesystem_metrics_lookup
		ON filesystem_metrics(host_id, service_name, collected_at);`

	// createNetworkMetricsTable creates the network_metrics table
	//
	// This table stores network interface metrics (link status, traffic, errors).
	// Only populated for network interface services (type 8).
	//
	// Columns:
	//   - id: Auto-incrementing integer
	//   - host_id: Which host this metric is from
	//   - service_name: Network interface service name (e.g., "Ethernet")
	//   - link_state: Link status (1=up, 0=down)
	//   - link_speed: Speed in bits per second (e.g., 1000000000 = 1 Gbps)
	//   - link_duplex: Duplex mode (1=full, 0=half, -1=unknown; bridges/VLANs often report -1)
	//   - download_packets_now: Current download packets per second
	//   - download_packets_total: Total download packets since boot
	//   - download_bytes_now: Current download bytes per second
	//   - download_bytes_total: Total download bytes since boot
	//   - download_errors_now: Current download errors
	//   - download_errors_total: Total download errors since boot
	//   - upload_packets_now: Current upload packets per second
	//   - upload_packets_total: Total upload packets since boot
	//   - upload_bytes_now: Current upload bytes per second
	//   - upload_bytes_total: Total upload bytes since boot
	//   - upload_errors_now: Current upload errors
	//   - upload_errors_total: Total upload errors since boot
	//   - collected_at: When this data was collected
	//
	// This is time-series data like the metrics table, allowing us to
	// track network usage trends and detect performance issues.
	createNetworkMetricsTable = `
	CREATE TABLE IF NOT EXISTS network_metrics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		link_state INTEGER CHECK (link_state IN (0, 1)),
		link_speed INTEGER CHECK (link_speed >= 0),
		link_duplex INTEGER CHECK (link_duplex IN (-1, 0, 1)),
		download_packets_now INTEGER CHECK (download_packets_now >= 0),
		download_packets_total INTEGER CHECK (download_packets_total >= 0),
		download_bytes_now INTEGER CHECK (download_bytes_now >= 0),
		download_bytes_total INTEGER CHECK (download_bytes_total >= 0),
		download_errors_now INTEGER CHECK (download_errors_now >= 0),
		download_errors_total INTEGER CHECK (download_errors_total >= 0),
		upload_packets_now INTEGER CHECK (upload_packets_now >= 0),
		upload_packets_total INTEGER CHECK (upload_packets_total >= 0),
		upload_bytes_now INTEGER CHECK (upload_bytes_now >= 0),
		upload_bytes_total INTEGER CHECK (upload_bytes_total >= 0),
		upload_errors_now INTEGER CHECK (upload_errors_now >= 0),
		upload_errors_total INTEGER CHECK (upload_errors_total >= 0),
		collected_at DATETIME NOT NULL,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);`

	// createNetworkMetricsIndex creates index for fast network metrics queries
	//
	// Optimizes queries like:
	// "Show me network traffic for eth0 on host123 over the last hour"
	createNetworkMetricsIndex = `
	CREATE INDEX IF NOT EXISTS idx_network_metrics_lookup
		ON network_metrics(host_id, service_name, collected_at);`

	createNetworkMetricsRetentionIndex = `
	CREATE INDEX IF NOT EXISTS idx_network_metrics_retention
		ON network_metrics(collected_at);`

	// createFileMetricsTable creates the file_metrics table
	//
	// This table stores file monitoring metrics (permissions, size, timestamps, checksums).
	// Only populated for file services (type 2).
	//
	// Columns:
	//   - id: Auto-incrementing integer
	//   - host_id: Which host this metric is from
	//   - service_name: File service name (e.g., "client-cert")
	//   - mode: File permission mode (e.g., "644", "755")
	//   - uid: User ID of file owner
	//   - gid: Group ID of file owner
	//   - size: File size in bytes
	//   - hardlink: Number of hard links to the file
	//   - access_time: Last access time (Unix timestamp)
	//   - change_time: Last change time (Unix timestamp)
	//   - modify_time: Last modification time (Unix timestamp)
	//   - checksum_type: Checksum algorithm (MD5, SHA1)
	//   - checksum_value: Checksum hash value
	//   - collected_at: When this data was collected
	//
	// This is time-series data like the metrics table, allowing us to
	// track file changes over time and detect unauthorized modifications.
	createFileMetricsTable = `
	CREATE TABLE IF NOT EXISTS file_metrics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		mode TEXT,
		uid INTEGER CHECK (uid >= 0),
		gid INTEGER CHECK (gid >= 0),
		size INTEGER CHECK (size >= 0),
		hardlink INTEGER CHECK (hardlink >= 0),
		access_time INTEGER CHECK (access_time >= 0),
		change_time INTEGER CHECK (change_time >= 0),
		modify_time INTEGER CHECK (modify_time >= 0),
		checksum_type TEXT,
		checksum_value TEXT,
		collected_at DATETIME NOT NULL,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);`

	// createFileMetricsIndex creates index for fast file metrics queries
	//
	// Optimizes queries like:
	// "Show me file changes for client-cert on host123 over the last week"
	createFileMetricsIndex = `
	CREATE INDEX IF NOT EXISTS idx_file_metrics_lookup
		ON file_metrics(host_id, service_name, collected_at);`

	// createProgramMetricsTable creates the program_metrics table
	//
	// This table stores program status check metrics (exit status, output).
	// Only populated for program services (type 7).
	//
	// Columns:
	//   - id: Auto-incrementing integer
	//   - host_id: Which host this metric is from
	//   - service_name: Program service name (e.g., "temperature")
	//   - started: Unix timestamp when program was last executed
	//   - exit_status: Program exit status code (0=success, non-zero=error)
	//   - output: Program stdout/stderr output (up to 512 bytes)
	//   - collected_at: When this data was collected
	//
	// This is time-series data like the metrics table, allowing us to
	// track program execution history and output over time.
	createProgramMetricsTable = `
	CREATE TABLE IF NOT EXISTS program_metrics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		started INTEGER CHECK (started >= 0),
		exit_status INTEGER,
		output TEXT,
		collected_at DATETIME NOT NULL,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);`

	// createProgramMetricsIndex creates index for fast program metrics queries
	//
	// Optimizes queries like:
	// "Show me program execution history for temperature on host123 over the last day"
	createProgramMetricsIndex = `
	CREATE INDEX IF NOT EXISTS idx_program_metrics_lookup
		ON program_metrics(host_id, service_name, collected_at);`

	// createRemoteHostMetricsTable creates the remote_host_metrics table
	//
	// This table stores remote host monitoring metrics (ping, port, unix socket response times).
	// Only populated for remote host services (type 4) and process services with unix sockets (type 3).
	//
	// Columns:
	//   - id: Auto-incrementing integer
	//   - host_id: Which host this metric is from
	//   - service_name: Remote host service name (e.g., "homeassistant")
	//   - icmp_type: ICMP check type (usually "Ping")
	//   - icmp_responsetime: Ping response time in seconds (e.g., 0.000348)
	//   - port_hostname: Hostname/IP being monitored for port checks
	//   - port_number: Port number being monitored
	//   - port_protocol: Protocol being used (DEFAULT, etc.)
	//   - port_type: Connection type (TCP, UDP)
	//   - port_responsetime: Port response time in seconds (e.g., 0.000755)
	//   - unix_path: Unix socket path (for process services with unix socket monitoring)
	//   - unix_protocol: Unix socket protocol
	//   - unix_responsetime: Unix socket response time in seconds (-1.0 if failed)
	//   - collected_at: When this data was collected
	//
	// This is time-series data like the metrics table, allowing us to
	// track response times over time and detect network issues or service degradation.
	createRemoteHostMetricsTable = `
	CREATE TABLE IF NOT EXISTS remote_host_metrics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_id TEXT NOT NULL,
		service_name TEXT NOT NULL,
		icmp_type TEXT,
		icmp_responsetime REAL CHECK (icmp_responsetime >= 0),
		port_hostname TEXT,
		port_number INTEGER CHECK (port_number > 0 AND port_number <= 65535),
		port_protocol TEXT,
		port_type TEXT,
		port_responsetime REAL CHECK (port_responsetime >= 0),
		unix_path TEXT,
		unix_protocol TEXT,
		unix_responsetime REAL,
		collected_at DATETIME NOT NULL,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);`

	// createRemoteHostMetricsIndex creates index for fast remote host metrics queries
	//
	// Optimizes queries like:
	// "Show me ping response times for homeassistant on host123 over the last week"
	createRemoteHostMetricsIndex = `
	CREATE INDEX IF NOT EXISTS idx_remote_host_metrics_lookup
		ON remote_host_metrics(host_id, service_name, collected_at);`

	// createHostAvailabilityTable creates the host_availability table
	//
	// This table stores host availability history for time-series graphing.
	// It records the health status of each host over time based on heartbeat monitoring.
	//
	// Columns:
	//   - id: Auto-incrementing integer
	//   - host_id: Which host this availability record is for
	//   - timestamp: When this status was recorded (Unix timestamp)
	//   - status: Health status ('green', 'yellow', 'red')
	//   - last_seen: Last time host reported data (Unix timestamp)
	//   - poll_interval: Monit poll interval in seconds (for reference)
	//
	// Status meanings:
	//   - 'green': Host is online and healthy (last_seen < poll_interval * 2)
	//   - 'yellow': Host is in warning state (last_seen between poll_interval * 2 and * 4)
	//   - 'red': Host is offline (last_seen > poll_interval * 4)
	//
	// This is time-series data that allows tracking host uptime/downtime over time.
	// Records are inserted:
	//   - When new data is received from a host (records 'green' status)
	//   - Periodically by background job (checks all hosts, records current status)
	createHostAvailabilityTable = `
	CREATE TABLE IF NOT EXISTS host_availability (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		host_id TEXT NOT NULL,
		timestamp INTEGER NOT NULL,
		status TEXT NOT NULL,
		last_seen INTEGER NOT NULL,
		poll_interval INTEGER NOT NULL,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
	);`

	// createHostAvailabilityIndex creates index for fast availability queries
	//
	// Optimizes queries like:
	// "Show me availability history for host123 over the last 24 hours"
	createHostAvailabilityIndex = `
	CREATE INDEX IF NOT EXISTS idx_host_availability_lookup
		ON host_availability(host_id, timestamp);`

	// createHostGroupsTable creates the hostgroups table
	//
	// This table stores unique hostgroup names.
	// Monit allows hosts to belong to one or more groups via the "set group" directive.
	//
	// Columns:
	//   - id: Auto-incrementing integer
	//   - name: Unique group name (e.g., "Workstation", "FreeBSD", "Production")
	//   - created_at: When this group was first seen
	//
	// Example groups: "Production", "Development", "Web Servers", "Database Servers"
	createHostGroupsTable = `
	CREATE TABLE IF NOT EXISTS hostgroups (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);`

	// createHostHostGroupsTable creates the host_hostgroups junction table
	//
	// This is a many-to-many relationship table between hosts and hostgroups.
	// A host can belong to multiple groups, and a group can contain multiple hosts.
	//
	// Columns:
	//   - host_id: Foreign key to hosts table
	//   - hostgroup_id: Foreign key to hostgroups table
	//
	// The UNIQUE constraint prevents duplicate associations.
	// CASCADE DELETE ensures that when a host is deleted, its group associations are also deleted.
	createHostHostGroupsTable = `
	CREATE TABLE IF NOT EXISTS host_hostgroups (
		host_id TEXT NOT NULL,
		hostgroup_id INTEGER NOT NULL,
		FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE,
		FOREIGN KEY (hostgroup_id) REFERENCES hostgroups(id) ON DELETE CASCADE,
		UNIQUE(host_id, hostgroup_id)
	);`

	// createHostHostGroupsIndex creates index for fast hostgroup lookups
	//
	// Optimizes queries like:
	// "Show me all hosts in the Production group"
	// "Show me all groups for host123"
	createHostHostGroupsIndex = `
	CREATE INDEX IF NOT EXISTS idx_host_hostgroups_host
		ON host_hostgroups(host_id);
	CREATE INDEX IF NOT EXISTS idx_host_hostgroups_group
		ON host_hostgroups(hostgroup_id);`
)

// DefaultMaxOpenConns is the pool size when DBOptions.MaxOpenConns is unset.
// SQLite still allows only one writer; a larger pool mainly adds SQLITE_BUSY
// races under concurrent collector pushes.
const DefaultMaxOpenConns = 10

// DefaultBusyTimeoutMs is how long SQLite retries on a locked database
// before returning SQLITE_BUSY, when DBOptions.BusyTimeoutMs is unset.
const DefaultBusyTimeoutMs = 5000

// DBOptions configures SQLite connection behaviour for InitDB.
// Zero fields keep the defaults (DefaultMaxOpenConns / DefaultBusyTimeoutMs).
// Set MaxOpenConns to 1 to serialize all DB work through one connection so
// writers queue in database/sql instead of racing on SQLITE_BUSY.
type DBOptions struct {
	MaxOpenConns  int // open connections in the pool; 1 serializes writes
	BusyTimeoutMs int // PRAGMA busy_timeout in milliseconds
}

func resolveDBOptions(opts ...DBOptions) DBOptions {
	o := DBOptions{
		MaxOpenConns:  DefaultMaxOpenConns,
		BusyTimeoutMs: DefaultBusyTimeoutMs,
	}
	if len(opts) == 0 {
		return o
	}
	if opts[0].MaxOpenConns > 0 {
		o.MaxOpenConns = opts[0].MaxOpenConns
	}
	if opts[0].BusyTimeoutMs > 0 {
		o.BusyTimeoutMs = opts[0].BusyTimeoutMs
	}
	return o
}

type sqliteConnector struct {
	path   string
	driver *sqlite.Driver
}

func (c sqliteConnector) Connect(context.Context) (driver.Conn, error) {
	return c.driver.Open(c.path)
}

func (c sqliteConnector) Driver() driver.Driver { return c.driver }

// InitDB opens (or creates) the SQLite database, runs migrations, and applies
// WAL / busy_timeout / pool settings. Optional DBOptions override the defaults;
// MaxOpenConns=1 serializes access through a single connection.
func InitDB(dbPath string, opts ...DBOptions) (*sql.DB, error) {
	o := resolveDBOptions(opts...)
	if len(opts) > 0 && (opts[0].MaxOpenConns < 0 || opts[0].BusyTimeoutMs < 0 || opts[0].BusyTimeoutMs > 2147483647) {
		return nil, fmt.Errorf("max_open_conns must be non-negative and busy_timeout_ms must be between 0 and 2147483647")
	}
	d := &sqlite.Driver{}
	d.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		// These settings are connection-local, including after pool recycling.
		for _, pragma := range []string{
			fmt.Sprintf("PRAGMA busy_timeout = %d", o.BusyTimeoutMs),
			"PRAGMA foreign_keys = ON",
			"PRAGMA synchronous = NORMAL",
			"PRAGMA cache_size = -8000",
		} {
			if _, err := conn.ExecContext(context.Background(), pragma, nil); err != nil {
				return fmt.Errorf("%s: %w", pragma, err)
			}
		}
		return nil
	})
	db := sql.OpenDB(sqliteConnector{path: dbPath, driver: d})
	// Migrations that temporarily disable foreign keys need the same connection.
	db.SetMaxOpenConns(1)

	// Test the connection by pinging the database
	//
	// db.Ping() actually tries to connect to the database.
	// This verifies:
	// - The database file can be accessed
	// - The file is a valid SQLite database
	// - We have read/write permissions
	//
	// Why ping?
	// - sql.Open() doesn't actually connect (lazy initialization)
	// - We want to fail early if there's a problem
	// - Better to find out now than on the first query
	err := db.Ping()
	if err != nil {
		// Failed to connect to database
		// This could mean:
		// - File permissions problem
		// - Corrupt database file
		// - Disk full
		db.Close() // Clean up the connection pool
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	log.Printf("[INFO] Connected to database: %s", dbPath)

	// Create schema_version table first
	// This must exist before we can check the version
	_, err = db.Exec(createSchemaVersionTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create schema_version table: %w", err)
	}

	// Check current schema version
	currentVersion, err := getSchemaVersion(db)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to get schema version: %w", err)
	}

	// If this is a new database (version = 0), set it to current version
	if currentVersion == 0 {
		log.Printf("[INFO] New database detected, initializing schema version %d", currentSchemaVersion)
		err = setSchemaVersion(db, currentSchemaVersion)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("failed to set schema version: %w", err)
		}
	} else if currentVersion < currentSchemaVersion {
		// Future migrations would go here
		log.Printf("[INFO] Migrating database from version %d to %d", currentVersion, currentSchemaVersion)
		err = migrateSchema(db, currentVersion, currentSchemaVersion)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("failed to migrate schema: %w", err)
		}
	} else if currentVersion > currentSchemaVersion {
		// Database is newer than this version of cmonit
		db.Close()
		return nil, fmt.Errorf("database schema version %d is newer than supported version %d - please upgrade cmonit",
			currentVersion, currentSchemaVersion)
	} else {
		log.Printf("[INFO] Database schema version %d is up to date", currentVersion)
	}

	// Enable Write-Ahead Logging (WAL) mode
	//
	// WAL improves concurrency:
	// - Readers don't block writers
	// - Writers don't block readers
	// - Only writers block other writers
	//
	// Default SQLite mode: readers and writers block each other (slow!)
	// WAL mode: supports concurrent readers and writers (suitable for web servers)
	//
	// Trade-off: Uses two extra files (.db-wal and .db-shm)
	_, err = db.Exec("PRAGMA journal_mode = WAL;")
	if err != nil {
		// WAL not available (very rare)
		// Log warning but continue (not critical)
		log.Printf("[WARN] Failed to enable WAL mode: %v", err)
	}

	db.SetMaxOpenConns(o.MaxOpenConns)
	db.SetConnMaxLifetime(time.Hour)
	log.Printf("[INFO] SQLite pool: max_open_conns=%d busy_timeout_ms=%d",
		o.MaxOpenConns, o.BusyTimeoutMs)

	// Create all tables
	//
	// IF NOT EXISTS means:
	// - If table exists: do nothing (success)
	// - If table doesn't exist: create it
	//
	// This makes InitDB() idempotent (safe to call multiple times)

	log.Printf("[INFO] Creating database schema...")

	// Create hosts table
	_, err = db.Exec(createHostsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create hosts table: %w", err)
	}

	// Create services table
	_, err = db.Exec(createServicesTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create services table: %w", err)
	}

	// Create the metric series dictionary and the metrics table
	_, err = db.Exec(createMetricSeriesTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create metric_series table: %w", err)
	}

	_, err = db.Exec(createMetricsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create metrics table: %w", err)
	}

	// Create latest_metrics table (cache of each series' most recent value).
	// Left empty on creation - see createLatestMetricsTable's comment for why.
	_, err = db.Exec(createLatestMetricsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create latest_metrics table: %w", err)
	}

	// Create events table
	_, err = db.Exec(createEventsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create events table: %w", err)
	}

	// Create events index
	_, err = db.Exec(createEventsIndex)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create events index: %w", err)
	}

	// Create filesystem_metrics table
	_, err = db.Exec(createFilesystemMetricsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create filesystem_metrics table: %w", err)
	}

	// Create filesystem_metrics index
	_, err = db.Exec(createFilesystemMetricsIndex)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create filesystem_metrics index: %w", err)
	}

	// Create network_metrics table
	_, err = db.Exec(createNetworkMetricsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create network_metrics table: %w", err)
	}

	// Create network_metrics index
	_, err = db.Exec(createNetworkMetricsIndex)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create network_metrics index: %w", err)
	}
	if _, err := db.Exec(createNetworkMetricsRetentionIndex); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create network_metrics retention index: %w", err)
	}

	// Create file_metrics table
	_, err = db.Exec(createFileMetricsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create file_metrics table: %w", err)
	}

	// Create file_metrics index
	_, err = db.Exec(createFileMetricsIndex)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create file_metrics index: %w", err)
	}

	// Create program_metrics table
	_, err = db.Exec(createProgramMetricsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create program_metrics table: %w", err)
	}

	// Create program_metrics index
	_, err = db.Exec(createProgramMetricsIndex)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create program_metrics index: %w", err)
	}

	// Create remote_host_metrics table
	_, err = db.Exec(createRemoteHostMetricsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create remote_host_metrics table: %w", err)
	}

	// Create remote_host_metrics index
	_, err = db.Exec(createRemoteHostMetricsIndex)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create remote_host_metrics index: %w", err)
	}

	// Create host_availability table
	_, err = db.Exec(createHostAvailabilityTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create host_availability table: %w", err)
	}

	// Create host_availability index
	_, err = db.Exec(createHostAvailabilityIndex)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create host_availability index: %w", err)
	}

	// Create hostgroups table
	_, err = db.Exec(createHostGroupsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create hostgroups table: %w", err)
	}

	// Create host_hostgroups junction table
	_, err = db.Exec(createHostHostGroupsTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create host_hostgroups table: %w", err)
	}

	// Create host_hostgroups indexes
	_, err = db.Exec(createHostHostGroupsIndex)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create host_hostgroups indexes: %w", err)
	}

	_, err = db.Exec(createAlertTables)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create alert tables: %w", err)
	}

	_, err = db.Exec(createAlertSilencesTable)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create alert_silences table: %w", err)
	}

	log.Printf("[INFO] Database schema created successfully")

	// Return the database connection
	// The caller is responsible for closing it with defer db.Close()
	return db, nil
}

// getSchemaVersion returns the current database schema version.
//
// Returns:
//   - version: Current schema version (0 if no version is set)
//   - error: nil if successful, error if query failed
func getSchemaVersion(db *sql.DB) (int, error) {
	var version int
	err := db.QueryRow("SELECT version FROM schema_version ORDER BY version DESC LIMIT 1").Scan(&version)
	if err == sql.ErrNoRows {
		// No version row exists yet, this is a new database
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to query schema version: %w", err)
	}
	return version, nil
}

// setSchemaVersion sets the database schema version.
//
// Parameters:
//   - db: Database connection
//   - version: Version number to set
//
// Returns:
//   - error: nil if successful, error if update failed
func setSchemaVersion(db queryer, version int) error {
	_, err := db.Exec("INSERT OR REPLACE INTO schema_version (version) VALUES (?)", version)
	if err != nil {
		return fmt.Errorf("failed to set schema version: %w", err)
	}
	log.Printf("[INFO] Set database schema version to %d", version)
	return nil
}

// migrateSchema performs database schema migrations.
//
// This function handles migrations from older schema versions to newer ones.
// Each migration step is a separate case that modifies the database structure.
//
// Parameters:
//   - db: Database connection
//   - fromVersion: Current schema version
//   - toVersion: Target schema version
//
// Returns:
//   - error: nil if migration succeeded, error if it failed
//
// How to add migrations:
// 1. Increment currentSchemaVersion constant
// 2. Add a new case in the switch statement below
// 3. Apply ALTER TABLE or other DDL statements
// 4. Update the version number
//
// Example future migration (version 1 -> 2):
//
//	case 1:
//	    // Add new column to hosts table
//	    _, err = db.Exec("ALTER TABLE hosts ADD COLUMN new_field TEXT")
//	    if err != nil {
//	        return fmt.Errorf("migration v1->v2 failed: %w", err)
//	    }
//	    err = setSchemaVersion(db, 2)
//	    if err != nil {
//	        return err
//	    }
//	    log.Printf("[INFO] Migrated to schema version 2")
//	    fromVersion = 2
func migrateSchema(db *sql.DB, fromVersion, toVersion int) error {
	log.Printf("[INFO] Starting schema migration from v%d to v%d", fromVersion, toVersion)

	// Apply migrations sequentially
	for fromVersion < toVersion {
		switch fromVersion {
		case 1:
			// Migration from version 1 to version 2
			// Add platform information and process metrics
			log.Printf("[INFO] Migrating from v1 to v2: Adding platform info and process metrics")

			// Add platform columns to hosts table
			migrations := []string{
				"ALTER TABLE hosts ADD COLUMN os_name TEXT",
				"ALTER TABLE hosts ADD COLUMN os_release TEXT",
				"ALTER TABLE hosts ADD COLUMN os_version TEXT",
				"ALTER TABLE hosts ADD COLUMN machine TEXT",
				"ALTER TABLE hosts ADD COLUMN cpu_count INTEGER",
				"ALTER TABLE hosts ADD COLUMN total_memory INTEGER",
				"ALTER TABLE hosts ADD COLUMN total_swap INTEGER",
				"ALTER TABLE hosts ADD COLUMN system_uptime INTEGER",
				"ALTER TABLE hosts ADD COLUMN boottime INTEGER",

				// Add process metrics columns to services table
				"ALTER TABLE services ADD COLUMN pid INTEGER",
				"ALTER TABLE services ADD COLUMN cpu_percent REAL",
				"ALTER TABLE services ADD COLUMN memory_percent REAL",
				"ALTER TABLE services ADD COLUMN memory_kb INTEGER",
			}

			for _, migration := range migrations {
				_, err := db.Exec(migration)
				if err != nil {
					return fmt.Errorf("migration v1->v2 failed on '%s': %w", migration, err)
				}
			}

			fromVersion = 2
			err := setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 2")

		case 2:
			// Migration from version 2 to version 3
			// Add Monit daemon uptime tracking for restart detection
			log.Printf("[INFO] Migrating from v2 to v3: Adding monit_uptime column")

			_, err := db.Exec("ALTER TABLE hosts ADD COLUMN monit_uptime INTEGER")
			if err != nil {
				return fmt.Errorf("migration v2->v3 failed: %w", err)
			}

			fromVersion = 3
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 3")

		case 3:
			// Migration from version 3 to version 4
			// Add filesystem_metrics table for filesystem service support
			log.Printf("[INFO] Migrating from v3 to v4: Adding filesystem_metrics table")

			_, err := db.Exec(createFilesystemMetricsTable)
			if err != nil {
				return fmt.Errorf("migration v3->v4 failed creating table: %w", err)
			}

			_, err = db.Exec(createFilesystemMetricsIndex)
			if err != nil {
				return fmt.Errorf("migration v3->v4 failed creating index: %w", err)
			}

			fromVersion = 4
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 4")

		case 4:
			// Migration from version 4 to version 5
			// Add network_metrics table for network interface service support
			log.Printf("[INFO] Migrating from v4 to v5: Adding network_metrics table")

			_, err := db.Exec(createNetworkMetricsTable)
			if err != nil {
				return fmt.Errorf("migration v4->v5 failed creating table: %w", err)
			}

			_, err = db.Exec(createNetworkMetricsIndex)
			if err != nil {
				return fmt.Errorf("migration v4->v5 failed creating index: %w", err)
			}

			fromVersion = 5
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 5")

		case 5:
			// Migration from version 5 to version 6
			// Add file_metrics and program_metrics tables
			log.Printf("[INFO] Migrating from v5 to v6: Adding file_metrics and program_metrics tables")

			// Create file_metrics table
			_, err := db.Exec(createFileMetricsTable)
			if err != nil {
				return fmt.Errorf("migration v5->v6 failed creating file_metrics table: %w", err)
			}

			_, err = db.Exec(createFileMetricsIndex)
			if err != nil {
				return fmt.Errorf("migration v5->v6 failed creating file_metrics index: %w", err)
			}

			// Create program_metrics table
			_, err = db.Exec(createProgramMetricsTable)
			if err != nil {
				return fmt.Errorf("migration v5->v6 failed creating program_metrics table: %w", err)
			}

			_, err = db.Exec(createProgramMetricsIndex)
			if err != nil {
				return fmt.Errorf("migration v5->v6 failed creating program_metrics index: %w", err)
			}

			fromVersion = 6
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 6")

		case 6:
			// Migration from version 6 to version 7
			// Add poll_interval column to hosts table for heartbeat-based health status
			log.Printf("[INFO] Migrating from v6 to v7: Adding poll_interval column to hosts table")

			_, err := db.Exec("ALTER TABLE hosts ADD COLUMN poll_interval INTEGER DEFAULT 30")
			if err != nil {
				return fmt.Errorf("migration v6->v7 failed: %w", err)
			}

			fromVersion = 7
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 7")

		case 7:
			// Migration from version 7 to version 8
			// Add remote_host_metrics table for Remote Host monitoring (ICMP, Port, Unix socket)
			log.Printf("[INFO] Migrating from v7 to v8: Adding remote_host_metrics table")

			// Create remote_host_metrics table
			_, err := db.Exec(createRemoteHostMetricsTable)
			if err != nil {
				return fmt.Errorf("migration v7->v8 failed creating remote_host_metrics table: %w", err)
			}

			_, err = db.Exec(createRemoteHostMetricsIndex)
			if err != nil {
				return fmt.Errorf("migration v7->v8 failed creating remote_host_metrics index: %w", err)
			}

			fromVersion = 8
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 8")

		case 8:
			// Migration from version 8 to version 9
			// Add host_availability table for tracking host uptime/downtime over time
			log.Printf("[INFO] Migrating from v8 to v9: Adding host_availability table")

			// Create host_availability table
			_, err := db.Exec(createHostAvailabilityTable)
			if err != nil {
				return fmt.Errorf("migration v8->v9 failed creating host_availability table: %w", err)
			}

			_, err = db.Exec(createHostAvailabilityIndex)
			if err != nil {
				return fmt.Errorf("migration v8->v9 failed creating host_availability index: %w", err)
			}

			fromVersion = 9
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 9")

		case 9:
			// Migration from version 9 to version 10
			// Add description field to hosts table for user-defined HTML notes
			log.Printf("[INFO] Migrating from v9 to v10: Adding description column to hosts table")

			_, err := db.Exec("ALTER TABLE hosts ADD COLUMN description TEXT DEFAULT ''")
			if err != nil {
				return fmt.Errorf("migration v9->v10 failed: %w", err)
			}

			fromVersion = 10
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 10")

		case 10:
			// Migration from version 10 to version 11
			// Add hostgroups and host_hostgroups tables for host group support
			log.Printf("[INFO] Migrating from v10 to v11: Adding hostgroups tables")

			// Create hostgroups table
			_, err := db.Exec(createHostGroupsTable)
			if err != nil {
				return fmt.Errorf("migration v10->v11 failed creating hostgroups table: %w", err)
			}

			// Create host_hostgroups junction table
			_, err = db.Exec(createHostHostGroupsTable)
			if err != nil {
				return fmt.Errorf("migration v10->v11 failed creating host_hostgroups table: %w", err)
			}

			// Create indexes
			_, err = db.Exec(createHostHostGroupsIndex)
			if err != nil {
				return fmt.Errorf("migration v10->v11 failed creating indexes: %w", err)
			}

			fromVersion = 11
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 11")

		case 11:
			// Migration from version 11 to version 12
			// Schema improvements: CASCADE DELETE, CHECK constraints, description length limit
			//
			// IMPORTANT: SQLite does not allow modifying existing table constraints.
			// The new constraints (CASCADE DELETE, CHECK constraints) are defined in the
			// table creation statements and will apply to:
			// - New databases created with InitDB()
			// - Tables created after this migration
			//
			// For existing tables in production databases:
			// - Existing data is not affected
			// - Foreign keys already have ON DELETE CASCADE via the DeleteHost() function
			// - CHECK constraints would require table recreation (not safe for production)
			//
			// The schema improvements include:
			// - All foreign keys now specify ON DELETE CASCADE
			// - CHECK constraints for data validation (percentages 0-100, positive integers)
			// - Description field limited to 8192 characters
			// - Service type constrained to 0-8
			// - Monitor status constrained to 0-2
			//
			// These improvements enhance data integrity for new installations and
			// document the intended constraints in the schema.
			log.Printf("[INFO] Migrating from v11 to v12: Schema improvements (CASCADE DELETE, CHECK constraints)")
			log.Printf("[INFO] Note: New constraints apply to new databases; existing tables unchanged")

			fromVersion = 12
			err := setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 12")

		case 12:
			log.Printf("[INFO] Migrating from v12 to v13: Adding alerting tables")

			_, err := db.Exec(createAlertTables)
			if err != nil {
				return fmt.Errorf("migration v12->v13 failed creating alert tables: %w", err)
			}

			fromVersion = 13
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 13")

		case 13:
			log.Printf("[INFO] Migrating from v13 to v14: Adding alert silences")

			_, err := db.Exec(createAlertSilencesTable)
			if err != nil {
				return fmt.Errorf("migration v13->v14 failed creating alert_silences table: %w", err)
			}

			fromVersion = 14
			err = setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 14")

		case 14:
			log.Printf("[INFO] Migrating from v14 to v15: Adding alert rule exclusions")

			// createAlertTables already has these columns for databases that
			// were created or migrated to v13 after they were added.
			cols := map[string]string{
				"exclude_host_pattern":    "TEXT NOT NULL DEFAULT '*'",
				"exclude_service_pattern": "TEXT NOT NULL DEFAULT ''",
			}
			for _, name := range []string{"exclude_host_pattern", "exclude_service_pattern"} {
				var n int
				err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('alert_rules') WHERE name = ?`, name).Scan(&n)
				if err != nil {
					return fmt.Errorf("migration v14->v15 failed inspecting alert_rules: %w", err)
				}
				if n > 0 {
					continue
				}
				if _, err := db.Exec("ALTER TABLE alert_rules ADD COLUMN " + name + " " + cols[name]); err != nil {
					return fmt.Errorf("migration v14->v15 failed adding %s: %w", name, err)
				}
			}

			fromVersion = 15
			err := setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 15")

		case 15:
			// The two indexes served only the latest CPU/memory lookups, which now
			// read latest_metrics. Dropping them freed about half of a 5.5 GB database.
			// (v17 later replaced the whole metrics table and its indexes.)
			log.Printf("[INFO] Migrating from v15 to v16: Dropping unused metrics indexes")

			for _, name := range []string{"idx_metrics_type_host", "idx_metrics_type_name_host"} {
				if _, err := db.Exec("DROP INDEX IF EXISTS " + name); err != nil {
					return fmt.Errorf("migration v15->v16 failed dropping %s: %w", name, err)
				}
			}

			fromVersion = 16
			err := setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 16")

		case 16:
			// metrics moves to a series dictionary plus a clustered (series_id, ts)
			// table with integer timestamps; see migrateMetricsToSeries. This can
			// take minutes on a large database and runs before the servers start.
			log.Printf("[INFO] Migrating from v16 to v17: Converting metrics to series table with integer timestamps")

			if err := migrateMetricsToSeries(db); err != nil {
				return fmt.Errorf("migration v16->v17 failed: %w", err)
			}

			fromVersion = 17
			err := setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 17")

		case 17:
			// hosts.last_seen used to be stored as Go's time.Time text, which
			// SQLite cannot parse; see lastSeenFormat.
			log.Printf("[INFO] Migrating from v17 to v18: Normalizing hosts.last_seen")

			if err := normalizeHostLastSeen(db); err != nil {
				return fmt.Errorf("migration v17->v18 failed: %w", err)
			}

			fromVersion = 18
			err := setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 18")

		case 18:
			log.Printf("[INFO] Migrating from v18 to v19: Adding path column to filesystem_metrics")

			// Fresh DBs already have path via createFilesystemMetricsTable.
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('filesystem_metrics') WHERE name = 'path'`).Scan(&n); err != nil {
				return fmt.Errorf("migration v18->v19 failed inspecting filesystem_metrics: %w", err)
			}
			if n == 0 {
				if _, err := db.Exec(`ALTER TABLE filesystem_metrics ADD COLUMN path TEXT`); err != nil {
					return fmt.Errorf("migration v18->v19 failed: %w", err)
				}
			}

			fromVersion = 19
			err := setSchemaVersion(db, fromVersion)
			if err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 19")

		case 19:
			// Monit sends <monitor> as a bitmask (0=off, 1=on, 2=init, 4=waiting).
			// Program checks with "every N cycles" report monitor=4 on skipped
			// cycles; the old CHECK (monitor <= 2) rejected those rows, after
			// which stale-service cleanup deleted the Program entries.
			// Bridges/VLANs report link duplex=-1 (unknown); old CHECK only
			// allowed 0/1, so network_metrics inserts failed.
			log.Printf("[INFO] Migrating from v19 to v20: Relax monitor and link_duplex CHECKs")

			if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
				return fmt.Errorf("migration v19->v20 failed disabling foreign_keys: %w", err)
			}

			tx, err := db.Begin()
			if err != nil {
				_, _ = db.Exec(`PRAGMA foreign_keys = ON`)
				return fmt.Errorf("migration v19->v20 failed beginning transaction: %w", err)
			}

			rebuild := func(dropSQL, createSQL, copySQL, indexSQL string) error {
				if _, err := tx.Exec(dropSQL); err != nil {
					return err
				}
				if _, err := tx.Exec(createSQL); err != nil {
					return err
				}
				if _, err := tx.Exec(copySQL); err != nil {
					return err
				}
				if indexSQL != "" {
					if _, err := tx.Exec(indexSQL); err != nil {
						return err
					}
				}
				return nil
			}

			if err := rebuild(
				`DROP TABLE IF EXISTS services_new`,
				`CREATE TABLE services_new (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					host_id TEXT NOT NULL,
					name TEXT NOT NULL,
					type INTEGER CHECK (type >= 0 AND type <= 8),
					status INTEGER CHECK (status >= 0),
					monitor INTEGER CHECK (monitor >= 0 AND monitor <= 7),
					pid INTEGER CHECK (pid > 0),
					cpu_percent REAL CHECK (cpu_percent >= 0),
					memory_percent REAL CHECK (memory_percent >= 0 AND memory_percent <= 100),
					memory_kb INTEGER CHECK (memory_kb >= 0),
					collected_at DATETIME,
					last_seen DATETIME DEFAULT CURRENT_TIMESTAMP,
					FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE,
					UNIQUE(host_id, name)
				)`,
				`INSERT INTO services_new
					(id, host_id, name, type, status, monitor, pid, cpu_percent, memory_percent, memory_kb, collected_at, last_seen)
					SELECT id, host_id, name, type, status, monitor, pid, cpu_percent, memory_percent, memory_kb, collected_at, last_seen
					FROM services`,
				"",
			); err != nil {
				_ = tx.Rollback()
				_, _ = db.Exec(`PRAGMA foreign_keys = ON`)
				return fmt.Errorf("migration v19->v20 services rebuild failed: %w", err)
			}
			if _, err := tx.Exec(`DROP TABLE services`); err != nil {
				_ = tx.Rollback()
				_, _ = db.Exec(`PRAGMA foreign_keys = ON`)
				return fmt.Errorf("migration v19->v20 drop services failed: %w", err)
			}
			if _, err := tx.Exec(`ALTER TABLE services_new RENAME TO services`); err != nil {
				_ = tx.Rollback()
				_, _ = db.Exec(`PRAGMA foreign_keys = ON`)
				return fmt.Errorf("migration v19->v20 rename services failed: %w", err)
			}

			if err := rebuild(
				`DROP TABLE IF EXISTS network_metrics_new`,
				`CREATE TABLE network_metrics_new (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					host_id TEXT NOT NULL,
					service_name TEXT NOT NULL,
					link_state INTEGER CHECK (link_state IN (0, 1)),
					link_speed INTEGER CHECK (link_speed >= 0),
					link_duplex INTEGER CHECK (link_duplex IN (-1, 0, 1)),
					download_packets_now INTEGER CHECK (download_packets_now >= 0),
					download_packets_total INTEGER CHECK (download_packets_total >= 0),
					download_bytes_now INTEGER CHECK (download_bytes_now >= 0),
					download_bytes_total INTEGER CHECK (download_bytes_total >= 0),
					download_errors_now INTEGER CHECK (download_errors_now >= 0),
					download_errors_total INTEGER CHECK (download_errors_total >= 0),
					upload_packets_now INTEGER CHECK (upload_packets_now >= 0),
					upload_packets_total INTEGER CHECK (upload_packets_total >= 0),
					upload_bytes_now INTEGER CHECK (upload_bytes_now >= 0),
					upload_bytes_total INTEGER CHECK (upload_bytes_total >= 0),
					upload_errors_now INTEGER CHECK (upload_errors_now >= 0),
					upload_errors_total INTEGER CHECK (upload_errors_total >= 0),
					collected_at DATETIME NOT NULL,
					FOREIGN KEY (host_id) REFERENCES hosts(id) ON DELETE CASCADE
				)`,
				`INSERT INTO network_metrics_new
					(id, host_id, service_name, link_state, link_speed, link_duplex,
					 download_packets_now, download_packets_total, download_bytes_now, download_bytes_total,
					 download_errors_now, download_errors_total, upload_packets_now, upload_packets_total,
					 upload_bytes_now, upload_bytes_total, upload_errors_now, upload_errors_total, collected_at)
					SELECT id, host_id, service_name, link_state, link_speed, link_duplex,
					 download_packets_now, download_packets_total, download_bytes_now, download_bytes_total,
					 download_errors_now, download_errors_total, upload_packets_now, upload_packets_total,
					 upload_bytes_now, upload_bytes_total, upload_errors_now, upload_errors_total, collected_at
					FROM network_metrics`,
				`CREATE INDEX IF NOT EXISTS idx_network_metrics_lookup
					ON network_metrics_new(host_id, service_name, collected_at)`,
			); err != nil {
				_ = tx.Rollback()
				_, _ = db.Exec(`PRAGMA foreign_keys = ON`)
				return fmt.Errorf("migration v19->v20 network_metrics rebuild failed: %w", err)
			}
			if _, err := tx.Exec(`DROP TABLE network_metrics`); err != nil {
				_ = tx.Rollback()
				_, _ = db.Exec(`PRAGMA foreign_keys = ON`)
				return fmt.Errorf("migration v19->v20 drop network_metrics failed: %w", err)
			}
			if _, err := tx.Exec(`ALTER TABLE network_metrics_new RENAME TO network_metrics`); err != nil {
				_ = tx.Rollback()
				_, _ = db.Exec(`PRAGMA foreign_keys = ON`)
				return fmt.Errorf("migration v19->v20 rename network_metrics failed: %w", err)
			}

			if err := tx.Commit(); err != nil {
				_, _ = db.Exec(`PRAGMA foreign_keys = ON`)
				return fmt.Errorf("migration v19->v20 commit failed: %w", err)
			}
			if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
				return fmt.Errorf("migration v19->v20 failed re-enabling foreign_keys: %w", err)
			}

			fromVersion = 20
			if err := setSchemaVersion(db, fromVersion); err != nil {
				return err
			}
			log.Printf("[INFO] Successfully migrated to schema version 20")

		case 20:
			if err := migrateNetworkMetricsRetention(db); err != nil {
				return fmt.Errorf("migration v20->v21: %w", err)
			}
			fromVersion = 21

		default:
			return fmt.Errorf("no migration path from version %d", fromVersion)
		}
	}

	log.Printf("[INFO] Schema migration completed successfully")
	return nil
}
