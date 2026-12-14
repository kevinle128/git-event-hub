-- Systems that subscribe to events through the API, for example a project
-- tracker. A consumer gets every event of its providers and kinds, whoever
-- opened the pull request. The secret signs each delivery (HMAC-SHA256) and
-- is never returned by the API. kinds and providers are JSON arrays of text.
CREATE TABLE IF NOT EXISTS consumer_subscriptions (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	consumer   TEXT   NOT NULL UNIQUE,
	url        TEXT   NOT NULL,
	secret     TEXT   NOT NULL,
	kinds      TEXT   NOT NULL,
	providers  TEXT   NOT NULL,
	created_at BIGINT NOT NULL,
	updated_at BIGINT NOT NULL
);
