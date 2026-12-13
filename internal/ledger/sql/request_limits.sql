-- One counter per agent and operation, reused across windows and replicas.
CREATE TABLE grump_request_quota (
 actor text NOT NULL,
 operation text NOT NULL,
 resets_at timestamptz NOT NULL,
 attempts bigint NOT NULL,
 PRIMARY KEY (actor, operation)
);

CREATE FUNCTION grump_take_quota(who text, op text, cap bigint, at_time timestamptz)
RETURNS boolean LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO grump_request_quota AS q VALUES (who,op,at_time + interval '1 minute',1)
 ON CONFLICT (actor,operation) DO UPDATE SET
  attempts=CASE WHEN q.resets_at <= at_time THEN 1 ELSE q.attempts+1 END,
  resets_at=CASE WHEN q.resets_at <= at_time THEN excluded.resets_at ELSE q.resets_at END
 WHERE q.resets_at <= at_time OR q.attempts < cap;
 RETURN FOUND;
END
$$;

-- Slot zero is reserved for automatic recovery. Expiration recovers crashed callers.
CREATE TABLE grump_rpc_slot (
 slot integer PRIMARY KEY,
 payment text,
 lease_until timestamptz NOT NULL DEFAULT '-infinity'
);
INSERT INTO grump_rpc_slot(slot) SELECT generate_series(0,4);

CREATE FUNCTION grump_claim_rpc(pid text, owner_agent text)
RETURNS timestamptz LANGUAGE plpgsql AS $$
DECLARE
 automatic boolean := owner_agent IS NULL;
 at_time timestamptz;
 deadline timestamptz;
 free_slot integer;
BEGIN
 PERFORM pg_advisory_xact_lock(74240203);
 at_time := clock_timestamp();
 IF EXISTS (SELECT 1 FROM grump_rpc_slot WHERE payment=pid AND lease_until>at_time) THEN
  RETURN NULL;
 END IF;
 SELECT slot INTO free_slot FROM grump_rpc_slot
 WHERE (slot=0)=automatic AND lease_until<=at_time ORDER BY slot LIMIT 1;
 IF NOT FOUND THEN RETURN NULL; END IF;
 IF NOT automatic THEN
  IF NOT grump_take_quota(owner_agent,'rpc',12,at_time) THEN RETURN NULL; END IF;
  IF NOT grump_take_quota('','rpc',120,at_time) THEN RETURN NULL; END IF;
 END IF;
 deadline := at_time + interval '90 seconds';
 UPDATE grump_rpc_slot SET payment=pid,lease_until=deadline WHERE slot=free_slot;
 RETURN deadline;
END
$$;
