-- VOLATILE statements take fresh READ COMMITTED snapshots after the ledger lock.
CREATE OR REPLACE FUNCTION grump_reserve_batch(requests jsonb)
RETURNS TABLE (ordinal integer,state text,reason text,now_seconds bigint,existing jsonb,active_version text)
LANGUAGE plpgsql VOLATILE AS $$
DECLARE
 request record;
 saved grump_payment%ROWTYPE;
 new_payment grump_payment%ROWTYPE;
 active grump_policy%ROWTYPE;
 payments grump_payment[] := '{}';
 allocations grump_scope[] := '{}';
 scope_ids text[];
 budget_left numeric[];
 pending_left numeric[];
 velocity_left numeric[];
 scope_index integer;
 scope_indexes integer[];
 scope_slot integer;
 decision text;
 decision_time timestamptz;
 epoch_seconds bigint;
 second_bucket bigint;
 organization text := requests->0->'scopes'->>3;
BEGIN
 IF current_setting('transaction_isolation') <> 'read committed' THEN
  RAISE EXCEPTION 'grump reservations require READ COMMITTED';
 END IF;
 -- Other ledger changes take the exclusive side of this gate. Different
 -- organizations can reserve concurrently because they share no budget scopes.
 PERFORM pg_advisory_xact_lock_shared(74240202);
 PERFORM pg_advisory_xact_lock(74240202,hashtext(organization));
 SELECT p.* INTO STRICT active FROM grump_policy p;

 decision_time := clock_timestamp();
 epoch_seconds := floor(extract(epoch FROM decision_time));
 -- Ceiling preserves the strict > cutoff even for timestamps on a second boundary.
 second_bucket := ceil(extract(epoch FROM decision_time));

 IF NOT active.paused THEN
  SELECT array_agg(hierarchy.scope ORDER BY hierarchy.scope),
   array_agg((limits->>'Budget')::numeric - coalesce(x.reserved,0) -
    CASE WHEN limits->>'BudgetPeriod'='daily' THEN coalesce(d.settled,0) ELSE coalesce(x.settled,0) END ORDER BY hierarchy.scope),
   array_agg((limits->>'Pending')::numeric-coalesce(x.reserved,0) ORDER BY hierarchy.scope),
   array_agg((limits->>'PerMinute')::numeric-coalesce(rate.recent,0) ORDER BY hierarchy.scope)
  INTO scope_ids,budget_left,pending_left,velocity_left
  FROM (
   SELECT DISTINCT a.scope FROM jsonb_to_recordset(requests) AS r(scopes text[], version text)
   CROSS JOIN unnest(r.scopes) AS a(scope) WHERE r.version=active.version
  ) hierarchy
  CROSS JOIN LATERAL (SELECT active.document->'scopes'->hierarchy.scope AS limits) policy
  LEFT JOIN grump_exposure x USING (scope)
  LEFT JOIN grump_daily d ON limits->>'BudgetPeriod'='daily' AND d.scope=hierarchy.scope AND d.day=(decision_time AT TIME ZONE 'UTC')::date
  LEFT JOIN LATERAL (
   SELECT sum(v.reservations) AS recent FROM grump_velocity v
   WHERE v.scope=hierarchy.scope AND v.second>epoch_seconds-60
  ) rate ON true;
 END IF;

 FOR request IN SELECT * FROM jsonb_to_recordset(requests) AS r(
  ordinal integer, agent text, idem text, fingerprint text, amount bigint,
  recipient text, intent jsonb, id text, nonce text, ttl bigint,
  version text, scopes text[], denials text[]
 ) ORDER BY r.ordinal LOOP
  IF request.scopes[4] IS DISTINCT FROM organization OR organization IS NULL THEN
   RAISE EXCEPTION 'grump reservation batch spans organizations';
  END IF;
  SELECT p.* INTO saved FROM grump_payment p WHERE p.agent=request.agent AND p.idem=request.idem;
  IF NOT FOUND AND cardinality(payments)>0 THEN
   SELECT p.* INTO saved FROM unnest(payments) p WHERE p.agent=request.agent AND p.idem=request.idem;
  END IF;
  IF saved.id IS NOT NULL THEN
   IF saved.fingerprint <> request.fingerprint THEN
    RETURN QUERY SELECT request.ordinal,'conflict','',0::bigint,NULL::jsonb,'';
   ELSE
    RETURN QUERY SELECT request.ordinal,'existing','',0::bigint,to_jsonb(saved),'';
   END IF;
   CONTINUE;
  END IF;
  IF active.version <> request.version THEN
   RETURN QUERY SELECT request.ordinal,'refresh','',0::bigint,NULL::jsonb,active.version;
   CONTINUE;
  END IF;
  IF cardinality(request.scopes) IS DISTINCT FROM 4 OR cardinality(request.denials) IS DISTINCT FROM 4 THEN
   RAISE EXCEPTION 'grump reservation requires four scopes';
  END IF;

  -- Existing keys have already returned. Count all new durable decisions, including denials.
  IF NOT grump_take_quota(request.agent,'reserve',
    greatest(30,(active.document->'scopes'->request.agent->>'PerMinute')::bigint),decision_time) THEN
   RETURN QUERY SELECT request.ordinal,'throttled','',0::bigint,NULL::jsonb,'';
   CONTINUE;
  END IF;

  decision := '';
  scope_indexes := '{}';
  IF active.paused THEN
   decision := 'circuit_open';
  ELSE
   FOR scope_index IN 1..4 LOOP
    decision := request.denials[scope_index];
    EXIT WHEN decision <> '';
    scope_slot := array_position(scope_ids,request.scopes[scope_index]);
    IF budget_left[scope_slot] IS NULL OR pending_left[scope_slot] IS NULL OR velocity_left[scope_slot] IS NULL THEN
     RAISE EXCEPTION 'grump reservation scope is missing limits';
    END IF;
    decision := CASE
     WHEN budget_left[scope_slot] < request.amount THEN 'budget_exceeded'
     WHEN pending_left[scope_slot] < request.amount THEN 'pending_exceeded'
     WHEN velocity_left[scope_slot] < 1 THEN 'velocity_exceeded'
     ELSE '' END;
    EXIT WHEN decision <> '';
    scope_indexes := array_append(scope_indexes,scope_slot);
   END LOOP;
  END IF;

  new_payment.id := request.id;
  new_payment.agent := request.agent;
  new_payment.idem := request.idem;
  new_payment.fingerprint := request.fingerprint;
  new_payment.amount := request.amount;
  new_payment.recipient := request.recipient;
  new_payment.state := CASE WHEN decision='' THEN 'reserved' ELSE 'rejected' END;
  new_payment.reason := decision;
  new_payment.intent := request.intent;
  new_payment.nonce := request.nonce;
  new_payment.valid_after := epoch_seconds-1;
  new_payment.valid_before := epoch_seconds+request.ttl;
  new_payment.created_at := decision_time;
  payments := array_append(payments,new_payment);
  IF decision='' THEN
   FOREACH scope_slot IN ARRAY scope_indexes LOOP
    budget_left[scope_slot] := budget_left[scope_slot]-request.amount;
    pending_left[scope_slot] := pending_left[scope_slot]-request.amount;
    velocity_left[scope_slot] := velocity_left[scope_slot]-1;
    allocations := array_append(allocations,ROW(new_payment.id,scope_ids[scope_slot],decision_time)::grump_scope);
   END LOOP;
  END IF;
  RETURN QUERY SELECT request.ordinal,new_payment.state,decision,epoch_seconds,NULL::jsonb,active.version;
 END LOOP;

 IF cardinality(payments)=0 THEN RETURN; END IF;
 PERFORM set_config('grump.velocity_writer','1',true);
 WITH inserted AS (
  INSERT INTO grump_payment
   (id,agent,idem,fingerprint,amount,recipient,state,reason,intent,nonce,valid_after,valid_before,created_at)
  SELECT p.id,p.agent,p.idem,p.fingerprint,p.amount,p.recipient,p.state,p.reason,p.intent,p.nonce,
   p.valid_after,p.valid_before,p.created_at FROM unnest(payments) p
  RETURNING id,amount
 ), allocated AS (
  INSERT INTO grump_scope(payment,scope,reserved_at)
  SELECT a.payment,a.scope,a.reserved_at FROM unnest(allocations) a JOIN inserted ON inserted.id=a.payment
  RETURNING payment,scope
 ), changes AS (
  SELECT a.scope,sum(p.amount) AS total,count(*) AS reservations FROM allocated a JOIN inserted p ON p.id=a.payment GROUP BY a.scope
 ), exposure AS (
  INSERT INTO grump_exposure(scope,reserved,settled)
  SELECT scope,total,0 FROM changes
  ON CONFLICT(scope) DO UPDATE SET reserved=grump_exposure.reserved+excluded.reserved
 ), velocity AS (
  INSERT INTO grump_velocity(scope,second,reservations)
  SELECT scope,second_bucket,reservations FROM changes
  ON CONFLICT(scope,second) DO UPDATE SET reservations=grump_velocity.reservations+excluded.reservations
 )
 INSERT INTO grump_event(payment,actor,version,state,detail)
 SELECT p.id,p.agent,active.version,event.state,event.detail
 FROM unnest(payments) WITH ORDINALITY p
 JOIN inserted ON inserted.id=p.id
 CROSS JOIN LATERAL (VALUES (1,'requested',''),(2,p.state,p.reason)) AS event(ordering,state,detail)
 ORDER BY p.ordinality,event.ordering;
END
$$;
