-- +cuelight Up
-- Only the latest signal and the latest report per node are retained. Join
-- both through the current assignment, including on a same-media refresh.
CREATE TABLE node_signals (
  node_id uuid PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  event_epoch uuid NOT NULL,
  assignment_id uuid NOT NULL REFERENCES assignments(id) ON DELETE CASCADE,
  id uuid NOT NULL,
  type text NOT NULL CHECK (octet_length(type) BETWEEN 1 AND 96),
  payload json NOT NULL CHECK (octet_length(payload::text) <= 4096),
  expires_at timestamptz NOT NULL,
  result text CHECK (result IN ('accepted', 'ignored', 'unsupported', 'failed')),
  status json CHECK (octet_length(status::text) <= 4096)
);
CREATE TABLE node_program_state (
  node_id uuid PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  event_epoch uuid NOT NULL,
  assignment_id uuid NOT NULL REFERENCES assignments(id) ON DELETE CASCADE,
  seq bigint NOT NULL CHECK (seq > 0),
  state json NOT NULL CHECK (octet_length(state::text) <= 8192),
  caused_by uuid,
  seen_at timestamptz NOT NULL
);
-- A superseded request ID can never become a new delivery, even from another actor.
CREATE UNIQUE INDEX signal_receipt_id ON audit_events ((result->>'signalId'))
  WHERE action='mcp.node_signal' AND result->>'outcome'='ok';
CREATE INDEX signal_rate_window ON audit_events (created_at)
  WHERE action='mcp.node_signal' AND result->>'outcome'='ok';

-- +cuelight Down
DROP INDEX signal_rate_window;
DROP INDEX signal_receipt_id;
DROP TABLE node_program_state;
DROP TABLE node_signals;
