CREATE TABLE grump_policy (
 singleton boolean PRIMARY KEY CHECK (singleton),
 version text NOT NULL,
 document jsonb NOT NULL,
 paused boolean NOT NULL DEFAULT false
);

CREATE TABLE grump_policy_version (
 version text PRIMARY KEY,
 document jsonb NOT NULL
);

CREATE TABLE grump_payment (
 id text PRIMARY KEY,
 agent text NOT NULL,
 idem text NOT NULL,
 fingerprint text NOT NULL,
 amount bigint NOT NULL CHECK (amount > 0),
 recipient text NOT NULL,
 state text NOT NULL CHECK (state IN ('rejected','reserved','unknown','signed','settled','expired')),
 reason text NOT NULL DEFAULT '',
 intent jsonb NOT NULL,
 nonce text NOT NULL UNIQUE,
 valid_after bigint NOT NULL,
 valid_before bigint NOT NULL CHECK (valid_before > valid_after),
 signature text NOT NULL DEFAULT '',
 tx_hash text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 settled_at timestamptz,
 reconcile_after timestamptz NOT NULL DEFAULT '-infinity',
 UNIQUE (agent, idem)
);

CREATE INDEX grump_reconcile_due ON grump_payment(reconcile_after,id)
 WHERE state IN ('reserved','signed','unknown');

CREATE TABLE grump_scope (
 payment text NOT NULL REFERENCES grump_payment(id),
 scope text NOT NULL,
 reserved_at timestamptz NOT NULL,
 PRIMARY KEY (payment,scope)
);

CREATE TABLE grump_exposure (
 scope text PRIMARY KEY,
 reserved numeric NOT NULL CHECK (reserved >= 0),
 settled numeric NOT NULL CHECK (settled >= 0)
);

CREATE TABLE grump_daily (
 scope text NOT NULL,
 day date NOT NULL,
 settled numeric NOT NULL CHECK (settled >= 0),
 PRIMARY KEY (scope,day)
);

CREATE TABLE grump_velocity (
 scope text NOT NULL,
 second bigint NOT NULL,
 reservations bigint NOT NULL CHECK (reservations > 0),
 PRIMARY KEY (scope,second)
);

CREATE TABLE grump_event (
 seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 payment text REFERENCES grump_payment(id),
 actor text NOT NULL,
 version text NOT NULL,
 state text NOT NULL,
 detail text NOT NULL,
 at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX grump_event_payment ON grump_event(payment,state,seq);
CREATE INDEX grump_event_policy_update ON grump_event(seq) WHERE state='policy_updated';

CREATE FUNCTION grump_check_velocity_writer() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF current_setting('grump.velocity_writer',true) IS DISTINCT FROM '1' THEN
  RAISE EXCEPTION 'grump ledger requires a writer with rolling velocity counters';
 END IF;
 RETURN NEW;
END
$$;
CREATE TRIGGER grump_payment_velocity_writer
 BEFORE INSERT OR UPDATE OF state ON grump_payment
 FOR EACH ROW EXECUTE FUNCTION grump_check_velocity_writer();
CREATE TRIGGER grump_policy_velocity_writer
 BEFORE INSERT OR UPDATE ON grump_policy
 FOR EACH ROW EXECUTE FUNCTION grump_check_velocity_writer();
