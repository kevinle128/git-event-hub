-- Machines that connected to the event stream. Each has its own outbox queue
-- "machine/<machine_id>". last_seen_at says when the machine was last
-- connected; the hub removes a machine and its queue when that is too old.
CREATE TABLE IF NOT EXISTS machines (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	machine_id   TEXT   NOT NULL UNIQUE,
	name         TEXT   NOT NULL,
	last_seen_at BIGINT NOT NULL,
	created_at   BIGINT NOT NULL
);
