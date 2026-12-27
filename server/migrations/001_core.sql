-- skip-if-exists: tenants
-- Core schema baseline: every table the open-source server uses.
-- On a database that already has these tables (built by the old numbered migrations) this file is
-- only recorded as applied. Add the next change as 002_<name>.sql; never edit this file.


CREATE FUNCTION bind_box_egress_allocation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF NEW.egress <> 'dedicated' THEN
  NEW.egress_allocation_id := '';
 ELSIF NEW.egress_allocation_id = '' THEN
  SELECT allocation_id INTO NEW.egress_allocation_id FROM egress_ips
   WHERE tenant_id=NEW.tenant_id AND resource_id=NEW.egress_id AND released_at IS NULL;
  NEW.egress_allocation_id := COALESCE(NEW.egress_allocation_id,'');
 END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION feedback_binding_target_exists() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.review_id LIKE 'dsn\_%' THEN
        PERFORM 1 FROM design_versions WHERE tenant_id = NEW.tenant_id AND id = NEW.review_id;
    ELSE
        PERFORM 1 FROM reviews WHERE tenant_id = NEW.tenant_id AND box_id = NEW.box_id AND id = NEW.review_id;
    END IF;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'feedback binding target % not found', NEW.review_id USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION feedback_bindings_drop_with_design() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    DELETE FROM feedback_review_bindings WHERE tenant_id = OLD.tenant_id AND review_id = OLD.id;
    RETURN OLD;
END $$;

CREATE FUNCTION feedback_bindings_drop_with_target() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    DELETE FROM feedback_review_bindings WHERE tenant_id = OLD.tenant_id AND box_id = OLD.box_id AND review_id = OLD.id;
    RETURN OLD;
END $$;

CREATE FUNCTION usage_events_charge_employee_only() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path FROM CURRENT
    AS $$
DECLARE
    employee_box BOOLEAN;
    system_box BOOLEAN;
    from_at TIMESTAMPTZ;
BEGIN
    IF NEW.box_id IS NULL THEN
        NEW.credits := 0;
        RETURN NEW;
    END IF;
    SELECT employee, system_work INTO employee_box, system_box FROM boxes WHERE id = NEW.box_id;
    IF COALESCE(employee_box, false) THEN
        RETURN NEW;
    END IF;
    SELECT d.charge_from INTO from_at FROM direct_use_charge d;
    IF employee_box IS NULL OR system_box OR from_at IS NULL OR NEW.at < from_at THEN
        NEW.credits := 0;
    END IF;
    RETURN NEW;
END
$$;


SET default_tablespace = '';

SET default_table_access_method = heap;

CREATE TABLE direct_use_charge (
    only_row boolean DEFAULT true NOT NULL,
    charge_from timestamp with time zone,
    CONSTRAINT direct_use_charge_only_row_check CHECK (only_row)
);

CREATE TABLE agents (
    tenant_id text NOT NULL,
    id text NOT NULL,
    client text DEFAULT ''::text NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    left_at timestamp with time zone
);

CREATE TABLE api_keys (
    id text NOT NULL,
    tenant_id text NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    prefix text NOT NULL,
    key_hash text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone,
    revoked_at timestamp with time zone,
    client_id text,
    grant_id text,
    expires_at timestamp with time zone
);

CREATE TABLE box_demand (
    size numeric NOT NULL,
    last_at timestamp with time zone DEFAULT now() NOT NULL,
    misses bigint DEFAULT 1 NOT NULL,
    features text[] DEFAULT '{}'::text[] NOT NULL,
    CONSTRAINT box_demand_size_check CHECK (size BETWEEN 0.5 AND 8 AND size * 2 = trunc(size * 2))
);

CREATE TABLE box_egress (
    box_id text NOT NULL,
    host_id text NOT NULL,
    applied_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE box_events (
    id bigint NOT NULL,
    tenant_id text NOT NULL,
    box_id text NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL,
    kind text NOT NULL,
    summary text DEFAULT ''::text NOT NULL,
    ms integer,
    ok boolean DEFAULT true NOT NULL,
    target text,
    note text DEFAULT ''::text NOT NULL,
    actor text DEFAULT ''::text NOT NULL,
    detail text DEFAULT ''::text NOT NULL,
    repo text,
    media jsonb,
    exit_code integer,
    signal text,
    timed_out boolean DEFAULT false NOT NULL,
    error text,
    hidden_at timestamp with time zone,
    setup text DEFAULT ''::text NOT NULL
);

CREATE SEQUENCE box_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE box_events_id_seq OWNED BY box_events.id;

CREATE TABLE box_messages (
    id bigint NOT NULL,
    tenant_id text NOT NULL,
    box_id text,
    at timestamp with time zone DEFAULT now() NOT NULL,
    sender text NOT NULL,
    text text NOT NULL,
    delivered_at timestamp with time zone,
    images jsonb DEFAULT '[]'::jsonb NOT NULL,
    report jsonb DEFAULT '{}'::jsonb NOT NULL,
    report_id text,
    design_id text,
    nudged_at timestamp with time zone,
    CONSTRAINT box_messages_sender_check CHECK ((sender = ANY (ARRAY['agent'::text, 'human'::text, 'tester'::text]))),
    CONSTRAINT box_messages_target_check CHECK (((box_id IS NULL) <> (design_id IS NULL)))
);

CREATE SEQUENCE box_messages_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE box_messages_id_seq OWNED BY box_messages.id;

CREATE TABLE box_url_access (
    tenant_id text NOT NULL,
    allowed_ips text[] DEFAULT '{}'::text[] NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT box_url_access_allowed_ips_check CHECK ((cardinality(allowed_ips) <= 50))
);

CREATE TABLE box_versions (
    id text NOT NULL,
    tenant_id text NOT NULL,
    service text NOT NULL,
    label text NOT NULL,
    image text NOT NULL,
    git_sha text DEFAULT ''::text NOT NULL,
    note text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE boxes (
    id text NOT NULL,
    tenant_id text,
    status text NOT NULL,
    status_reason text DEFAULT ''::text NOT NULL,
    started_from text,
    instance_id text DEFAULT ''::text NOT NULL,
    instance_type text DEFAULT ''::text NOT NULL,
    lifecycle text NOT NULL,
    availability_zone text DEFAULT ''::text NOT NULL,
    private_ip text DEFAULT ''::text NOT NULL,
    public_ip text DEFAULT ''::text NOT NULL,
    scene_host text NOT NULL,
    box_token text NOT NULL,
    services jsonb DEFAULT '[]'::jsonb NOT NULL,
    external_base_url text DEFAULT ''::text NOT NULL,
    secret_names text[] DEFAULT '{}'::text[] NOT NULL,
    idle_timeout_min integer DEFAULT 0 NOT NULL,
    metered_until timestamp with time zone,
    egress_bytes_metered bigint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    claimed_at timestamp with time zone,
    ready_at timestamp with time zone,
    last_used_at timestamp with time zone,
    terminated_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    placement_kind text DEFAULT 'ec2'::text NOT NULL,
    placement_ref text DEFAULT ''::text NOT NULL,
    boxd_port integer DEFAULT 0 NOT NULL,
    scene_port integer DEFAULT 0 NOT NULL,
    rate_key text DEFAULT ''::text NOT NULL,
    frozen_at timestamp with time zone,
    size numeric DEFAULT 1 NOT NULL,
    toolchains text[] DEFAULT '{}'::text[] NOT NULL,
    egress_counter_raw bigint DEFAULT 0 NOT NULL,
    egress_bytes_total bigint DEFAULT 0 NOT NULL,
    claim_lease_until timestamp with time zone,
    name text DEFAULT ''::text NOT NULL,
    client_name text DEFAULT ''::text NOT NULL,
    environment_id text DEFAULT ''::text NOT NULL,
    image_id text DEFAULT ''::text NOT NULL,
    scene_key text,
    poster_key text DEFAULT ''::text NOT NULL,
    boxd_version text DEFAULT ''::text NOT NULL,
    boxd_features text[] DEFAULT '{}'::text[] NOT NULL,
    screen_in_use boolean DEFAULT false NOT NULL,
    goal text DEFAULT ''::text NOT NULL,
    agent_id text DEFAULT ''::text NOT NULL,
    screen_changed_at timestamp with time zone,
    orientation text DEFAULT 'landscape'::text NOT NULL,
    parked_uri text DEFAULT ''::text NOT NULL,
    thaw_claimed_until timestamp with time zone,
    origin_url text DEFAULT ''::text NOT NULL,
    employee boolean DEFAULT false NOT NULL,
    freezing_until timestamp with time zone,
    egress text DEFAULT ''::text NOT NULL,
    persist text[] DEFAULT '{}'::text[] NOT NULL,
    person_seen_at timestamp with time zone,
    resident boolean DEFAULT false NOT NULL,
    phone_restore text DEFAULT ''::text NOT NULL,
    phone_restore_until timestamp with time zone,
    phone_restore_error text DEFAULT ''::text NOT NULL,
    woken_ahead_at timestamp with time zone,
    kept_frozen_at timestamp with time zone,
    cold_uri text DEFAULT ''::text NOT NULL,
    cold_bytes bigint DEFAULT 0 NOT NULL,
    cold_at timestamp with time zone,
    cold_restore_at timestamp with time zone,
    stop_requested_at timestamp with time zone,
    project text DEFAULT ''::text NOT NULL,
    egress_id text DEFAULT 'default'::text NOT NULL,
    egress_allocation_id text DEFAULT ''::text NOT NULL,
    woken_ahead_until timestamp with time zone,
    burst_slot_ms_total bigint DEFAULT 0 NOT NULL,
    burst_counter_raw bigint DEFAULT 0 NOT NULL,
    burst_slot_ms_metered bigint DEFAULT 0 NOT NULL,
    system_work boolean DEFAULT false NOT NULL,
    CONSTRAINT boxes_boxd_port_check CHECK (((boxd_port >= 0) AND (boxd_port <= 65535))),
    CONSTRAINT boxes_egress_bytes_total_check CHECK ((egress_bytes_total >= 0)),
    CONSTRAINT boxes_egress_check CHECK ((egress = ANY (ARRAY[''::text, 'dedicated'::text]))),
    CONSTRAINT boxes_egress_counter_raw_check CHECK ((egress_counter_raw >= 0)),
    CONSTRAINT boxes_frozen_check CHECK (((status <> 'frozen'::text) OR (frozen_at IS NOT NULL))),
    CONSTRAINT boxes_id_check CHECK ((id ~ '^[a-z0-9]{6,32}$'::text)),
    CONSTRAINT boxes_idle_timeout_min_check CHECK ((idle_timeout_min >= 0)),
    CONSTRAINT boxes_lifecycle_check CHECK ((lifecycle = ANY (ARRAY['spot'::text, 'on_demand'::text]))),
    CONSTRAINT boxes_orientation_check CHECK ((orientation = ANY (ARRAY['portrait'::text, 'landscape'::text]))),
    CONSTRAINT boxes_owned_check CHECK (((status <> ALL (ARRAY['claimed'::text, 'ready'::text, 'takeover'::text, 'frozen'::text, 'stopping'::text])) OR ((tenant_id IS NOT NULL) AND (claimed_at IS NOT NULL) AND (started_from IS NOT NULL)))),
    CONSTRAINT boxes_placement_kind_check CHECK ((placement_kind = ANY (ARRAY['ec2'::text, 'microvm'::text]))),
    CONSTRAINT boxes_scene_port_check CHECK (((scene_port >= 0) AND (scene_port <= 65535))),
    CONSTRAINT boxes_size_check CHECK (size BETWEEN 0.5 AND 8 AND size * 2 = trunc(size * 2)),
    CONSTRAINT boxes_spare_check CHECK (((status <> 'spare'::text) OR ((tenant_id IS NULL) AND (claimed_at IS NULL) AND (started_from IS NULL)))),
    CONSTRAINT boxes_started_from_check CHECK ((started_from = ANY (ARRAY['spare'::text, 'cold'::text, 'snapshot'::text]))),
    CONSTRAINT boxes_status_check CHECK ((status = ANY (ARRAY['spare'::text, 'claimed'::text, 'ready'::text, 'takeover'::text, 'frozen'::text, 'stopping'::text, 'terminated'::text, 'interrupted'::text])))
);

CREATE TABLE build_artifacts (
    tenant_id text NOT NULL,
    fingerprint text NOT NULL,
    dir text NOT NULL,
    cmd text NOT NULL,
    "out" text[] NOT NULL,
    bytes bigint NOT NULL,
    hits integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE capacity_waits (
    wait_key text NOT NULL,
    size numeric NOT NULL,
    features text[] DEFAULT '{}'::text[] NOT NULL,
    first_at timestamp with time zone DEFAULT now() NOT NULL,
    last_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT capacity_waits_size_check CHECK (size BETWEEN 0.5 AND 8 AND size * 2 = trunc(size * 2)),
    CONSTRAINT capacity_waits_wait_key_check CHECK (((length(wait_key) >= 1) AND (length(wait_key) <= 128)))
);

CREATE TABLE design_versions (
    id text NOT NULL,
    tenant_id text NOT NULL,
    agent_id text DEFAULT ''::text NOT NULL,
    version integer NOT NULL,
    note text DEFAULT ''::text NOT NULL,
    spec jsonb NOT NULL,
    images jsonb DEFAULT '[]'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    design_id text NOT NULL,
    CONSTRAINT design_versions_version_check CHECK ((version > 0))
);

CREATE TABLE designs (
    id text NOT NULL,
    tenant_id text NOT NULL,
    kind text NOT NULL,
    topic text NOT NULL,
    box_id text,
    latest_version integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    seen_version integer DEFAULT 0 NOT NULL,
    final_version integer DEFAULT 0 NOT NULL,
    CONSTRAINT designs_kind_check CHECK ((kind = 'draft'::text)),
    CONSTRAINT designs_latest_version_check CHECK ((latest_version > 0))
);

CREATE TABLE device_hosts (
    host_id text NOT NULL,
    kind text NOT NULL,
    address text DEFAULT ''::text NOT NULL,
    ssh_user text DEFAULT ''::text NOT NULL,
    platforms text DEFAULT ''::text NOT NULL,
    slots_total integer DEFAULT 0 NOT NULL,
    slots_used integer DEFAULT 0 NOT NULL,
    state text DEFAULT 'booting'::text NOT NULL,
    report jsonb DEFAULT '{}'::jsonb NOT NULL,
    last_heartbeat_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    features text[] DEFAULT '{}'::text[] NOT NULL,
    start_failed_at timestamp with time zone,
    build_slots_total integer DEFAULT 0 NOT NULL,
    CONSTRAINT device_hosts_build_slots_total_check CHECK ((build_slots_total >= 0)),
    CONSTRAINT device_hosts_host_id_check CHECK ((host_id ~ '^[A-Za-z0-9._-]{1,64}$'::text)),
    CONSTRAINT device_hosts_kind_check CHECK ((kind = ANY (ARRAY['metal'::text, 'mac'::text]))),
    CONSTRAINT device_hosts_platforms_check CHECK ((platforms ~ '^[a-z,]*$'::text)),
    CONSTRAINT device_hosts_slots_total_check CHECK ((slots_total >= 0)),
    CONSTRAINT device_hosts_slots_used_check CHECK ((slots_used >= 0)),
    CONSTRAINT device_hosts_state_check CHECK ((state = ANY (ARRAY['booting'::text, 'ready'::text, 'draining'::text, 'gone'::text, 'stopped'::text, 'waking'::text])))
);

CREATE TABLE devices (
    id text NOT NULL,
    tenant_id text NOT NULL,
    box_id text NOT NULL,
    host_id text NOT NULL,
    platform text NOT NULL,
    os_version text DEFAULT ''::text NOT NULL,
    model text DEFAULT ''::text NOT NULL,
    serial text DEFAULT ''::text NOT NULL,
    device_port integer DEFAULT 0 NOT NULL,
    ssh_public_key text DEFAULT ''::text NOT NULL,
    status text DEFAULT 'starting'::text NOT NULL,
    fail_reason text DEFAULT ''::text NOT NULL,
    ready_at timestamp with time zone,
    metered_until timestamp with time zone,
    released_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    ssh_user text DEFAULT ''::text NOT NULL,
    frozen_at timestamp with time zone,
    box_port integer DEFAULT 0 NOT NULL,
    kind text DEFAULT 'phone'::text NOT NULL,
    used_at timestamp with time zone,
    wanted_at timestamp with time zone,
    attach_claimed_until timestamp with time zone,
    CONSTRAINT devices_box_port_check CHECK (((box_port >= 0) AND (box_port <= 65535))),
    CONSTRAINT devices_build_ios_check CHECK (((kind <> 'build'::text) OR (platform = 'ios'::text))),
    CONSTRAINT devices_device_port_check CHECK (((device_port >= 0) AND (device_port <= 65535))),
    CONSTRAINT devices_kind_check CHECK ((kind = ANY (ARRAY['phone'::text, 'build'::text]))),
    CONSTRAINT devices_platform_check CHECK ((platform = ANY (ARRAY['android'::text, 'ios'::text]))),
    CONSTRAINT devices_ready_check CHECK (((status <> 'ready'::text) OR (ready_at IS NOT NULL))),
    CONSTRAINT devices_released_check CHECK (((status <> 'released'::text) OR (released_at IS NOT NULL))),
    CONSTRAINT devices_ssh_user_check CHECK ((ssh_user ~ '^([A-Za-z0-9_][A-Za-z0-9._-]{0,63})?$'::text)),
    CONSTRAINT devices_status_check CHECK ((status = ANY (ARRAY['starting'::text, 'ready'::text, 'freezing'::text, 'frozen'::text, 'thawing'::text, 'releasing'::text, 'released'::text, 'failed'::text])))
);

CREATE TABLE egress_gateways (
    id text NOT NULL,
    state text NOT NULL,
    endpoint text NOT NULL,
    instance_id text DEFAULT ''::text NOT NULL,
    subnet_id text DEFAULT ''::text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    synced_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    available_at timestamp with time zone,
    retiring_at timestamp with time zone,
    ended_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    region text DEFAULT 'ap-northeast-1'::text NOT NULL,
    CONSTRAINT egress_gateways_region_nonempty CHECK ((region <> ''::text)),
    CONSTRAINT egress_gateways_state_check CHECK ((state = ANY (ARRAY['booting'::text, 'available'::text, 'retiring'::text, 'teardown'::text, 'removed'::text])))
);

CREATE TABLE egress_ip_meter (
    tenant_id text NOT NULL,
    metered_until timestamp with time zone,
    resource_id text DEFAULT 'default'::text NOT NULL
);

CREATE TABLE egress_ips (
    allocation_id text NOT NULL,
    tenant_id text NOT NULL,
    public_ip text NOT NULL,
    box_id text,
    placement text DEFAULT ''::text NOT NULL,
    eni_id text DEFAULT ''::text NOT NULL,
    private_ip text DEFAULT ''::text NOT NULL,
    association_id text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    released_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone DEFAULT now() NOT NULL,
    gateway_id text DEFAULT ''::text NOT NULL,
    proxy_generation integer DEFAULT 0 NOT NULL,
    hold_until timestamp with time zone,
    last_proxy_at timestamp with time zone,
    resource_id text DEFAULT 'default'::text NOT NULL,
    managed boolean DEFAULT false NOT NULL,
    region text DEFAULT 'ap-northeast-1'::text NOT NULL,
    CONSTRAINT egress_ips_proxy_generation_check CHECK ((proxy_generation >= 0)),
    CONSTRAINT egress_ips_region_nonempty CHECK ((region <> ''::text))
);

CREATE TABLE env_connection_endpoints (
    connection_id text NOT NULL,
    host text NOT NULL,
    port integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT env_connection_endpoints_host_check CHECK (((length(host) >= 1) AND (length(host) <= 253))),
    CONSTRAINT env_connection_endpoints_port_check CHECK (((port >= 1) AND (port <= 65535)))
);

CREATE TABLE env_connection_sessions (
    id text NOT NULL,
    connection_id text NOT NULL,
    task_addr text NOT NULL,
    remote_addr text DEFAULT ''::text NOT NULL,
    connector_version text DEFAULT ''::text NOT NULL,
    draining boolean DEFAULT false NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    heartbeat_at timestamp with time zone DEFAULT now() NOT NULL,
    rtt_ms integer
);

CREATE TABLE env_connections (
    id text NOT NULL,
    environment_id text NOT NULL,
    tenant_id text NOT NULL,
    name text NOT NULL,
    token_hash bytea NOT NULL,
    token_prefix text NOT NULL,
    last_seen_at timestamp with time zone,
    connector_version text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT env_connections_name_check CHECK (((length(name) >= 1) AND (length(name) <= 60)))
);

CREATE TABLE env_services (
    environment_id text NOT NULL,
    name text NOT NULL,
    source text NOT NULL,
    source_ref jsonb DEFAULT '{}'::jsonb NOT NULL,
    keys text[] DEFAULT '{}'::text[] NOT NULL,
    ciphertext bytea NOT NULL,
    synced_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT env_services_name_check CHECK ((name ~ '^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$'::text)),
    CONSTRAINT env_services_source_check CHECK ((source = ANY (ARRAY['aws-ecs'::text, 'dotenv'::text])))
);

CREATE TABLE environments (
    id text NOT NULL,
    tenant_id text NOT NULL,
    name text NOT NULL,
    external_base_url text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    aws_role_arn text DEFAULT ''::text NOT NULL,
    aws_region text DEFAULT ''::text NOT NULL,
    CONSTRAINT environments_name_check CHECK ((name ~ '^[a-z0-9][a-z0-9-]{0,31}$'::text))
);

CREATE TABLE feedback (
    id bigint NOT NULL,
    tenant_id text NOT NULL,
    box_id text DEFAULT ''::text NOT NULL,
    client_name text DEFAULT ''::text NOT NULL,
    task text NOT NULL,
    usage text NOT NULL,
    problems text NOT NULL,
    suggestions text NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL,
    status text DEFAULT 'open'::text NOT NULL,
    team_note text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT feedback_status_check CHECK ((status = ANY (ARRAY['open'::text, 'done'::text, 'wontfix'::text])))
);

CREATE TABLE feedback_card_sends (
    message_id bigint NOT NULL,
    tenant_id text NOT NULL,
    review_id text NOT NULL,
    instance text NOT NULL,
    attempts integer DEFAULT 1 NOT NULL,
    lease_until timestamp with time zone NOT NULL,
    sent_at timestamp with time zone,
    failed_at timestamp with time zone,
    error text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE feedback_cards (
    tenant_id text NOT NULL,
    review_id text NOT NULL,
    box_id text DEFAULT ''::text NOT NULL,
    design_id text DEFAULT ''::text NOT NULL,
    client text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    first_seen_at timestamp with time zone,
    last_seen_at timestamp with time zone,
    conversation_id text DEFAULT ''::text NOT NULL
);

CREATE TABLE feedback_consumers (
    tenant_id text NOT NULL,
    consumer_id text NOT NULL,
    agent_id text NOT NULL,
    host text NOT NULL,
    capability text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT feedback_consumers_agent_id_check CHECK ((agent_id <> ''::text)),
    CONSTRAINT feedback_consumers_capability_check CHECK ((capability <> ''::text)),
    CONSTRAINT feedback_consumers_host_check CHECK ((host ~ '^[a-z][a-z0-9-]{1,31}$'::text))
);

CREATE TABLE feedback_dispatches (
    message_id bigint NOT NULL,
    event_id text NOT NULL,
    tenant_id text NOT NULL,
    consumer_id text NOT NULL,
    box_id text,
    review_id text NOT NULL,
    report_id text NOT NULL,
    state text NOT NULL,
    lease_token text NOT NULL,
    lease_expires_at timestamp with time zone NOT NULL,
    acknowledged_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    host_inactive_at timestamp with time zone,
    CONSTRAINT feedback_dispatches_check CHECK (((state = 'leased'::text) = (acknowledged_at IS NULL))),
    CONSTRAINT feedback_dispatches_state_check CHECK ((state = ANY (ARRAY['leased'::text, 'host_accepted'::text, 'read'::text])))
);

CREATE SEQUENCE feedback_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE feedback_id_seq OWNED BY feedback.id;

CREATE TABLE feedback_review_bindings (
    tenant_id text NOT NULL,
    consumer_id text NOT NULL,
    box_id text,
    review_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    closed_seen_at timestamp with time zone,
    CONSTRAINT feedback_review_bindings_box_check CHECK (((review_id ~~ 'dsn\_%'::text) = (box_id IS NULL)))
);

CREATE TABLE hosts (
    host_id text NOT NULL,
    instance_id text DEFAULT ''::text NOT NULL,
    private_ip text DEFAULT ''::text NOT NULL,
    instance_type text DEFAULT ''::text NOT NULL,
    availability_zone text DEFAULT ''::text NOT NULL,
    image_id text DEFAULT ''::text NOT NULL,
    slots_total numeric DEFAULT 0 NOT NULL,
    slots_used numeric DEFAULT 0 NOT NULL,
    slots_frozen numeric DEFAULT 0 NOT NULL,
    golden_ready boolean DEFAULT false NOT NULL,
    state text DEFAULT 'booting'::text NOT NULL,
    report jsonb DEFAULT '{}'::jsonb NOT NULL,
    last_heartbeat_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    golden_sizes numeric[] DEFAULT '{1}'::numeric[] NOT NULL,
    slots_parked numeric DEFAULT 0 NOT NULL,
    features text[] DEFAULT '{}'::text[] NOT NULL,
    retiring_at timestamp with time zone,
    disk_free_bytes bigint,
    disk_total_bytes bigint,
    ami_id text DEFAULT ''::text NOT NULL,
    CONSTRAINT hosts_host_id_check CHECK ((host_id ~ '^[A-Za-z0-9._-]{1,64}$'::text)),
    CONSTRAINT hosts_state_check CHECK ((state = ANY (ARRAY['booting'::text, 'ready'::text, 'draining'::text, 'gone'::text])))
);

CREATE TABLE member_bindings (
    tenant_id text NOT NULL,
    member_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE oauth_clients (
    client_id text NOT NULL,
    client_name text NOT NULL,
    redirect_uris text[] NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE oauth_codes (
    code_hash text NOT NULL,
    tenant_id text NOT NULL,
    client_id text NOT NULL,
    redirect_uri text NOT NULL,
    redirect_given boolean NOT NULL,
    scope text NOT NULL,
    code_challenge text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    used_at timestamp with time zone,
    grant_id text
);

CREATE TABLE oauth_grants (
    id text NOT NULL,
    tenant_id text NOT NULL,
    client_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone
);

CREATE TABLE oauth_refresh_tokens (
    token_hash text NOT NULL,
    grant_id text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    used_at timestamp with time zone
);

CREATE TABLE oauth_requests (
    id text NOT NULL,
    client_id text NOT NULL,
    redirect_uri text NOT NULL,
    redirect_given boolean NOT NULL,
    state text NOT NULL,
    scope text NOT NULL,
    code_challenge text NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

CREATE TABLE oidc_keys (
    kid text NOT NULL,
    private_key bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE persist_folders (
    tenant_id text NOT NULL,
    name text NOT NULL,
    object_key text DEFAULT ''::text NOT NULL,
    sha256 text DEFAULT ''::text NOT NULL,
    bytes bigint DEFAULT 0 NOT NULL,
    manifest text DEFAULT ''::text NOT NULL,
    saved_at timestamp with time zone,
    saved_by_box text DEFAULT ''::text NOT NULL,
    box_id text,
    attached_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT persist_folders_bytes_check CHECK ((bytes >= 0)),
    CONSTRAINT persist_folders_name_check CHECK ((name ~ '^[a-z0-9][a-z0-9_-]{0,47}$'::text))
);

CREATE TABLE publish_findings (
    id text NOT NULL,
    tester_id text NOT NULL,
    report_no integer DEFAULT 0 NOT NULL,
    "position" integer NOT NULL,
    text text NOT NULL,
    image_key text DEFAULT ''::text NOT NULL,
    image_type text DEFAULT ''::text NOT NULL,
    source jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE publish_testers (
    id text NOT NULL,
    publish_id text NOT NULL,
    tenant_id text NOT NULL,
    kind text NOT NULL,
    review_id text NOT NULL,
    guest_key text DEFAULT ''::text NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    report_ids text[] DEFAULT '{}'::text[] NOT NULL,
    organized integer DEFAULT 0 NOT NULL,
    persona jsonb,
    steps jsonb DEFAULT '[]'::jsonb NOT NULL,
    status text NOT NULL,
    error text DEFAULT ''::text NOT NULL,
    decision text,
    decided_at timestamp with time zone,
    claim_hash text DEFAULT ''::text NOT NULL,
    member_id text DEFAULT ''::text NOT NULL,
    account bytea,
    rewarded_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT publish_testers_check CHECK (((kind = 'human'::text) = (cardinality(report_ids) > 0))),
    CONSTRAINT publish_testers_check1 CHECK (((organized >= 0) AND ((kind = 'ai'::text) OR (organized <= cardinality(report_ids))))),
    CONSTRAINT publish_testers_decision_check CHECK ((decision = ANY (ARRAY['accepted'::text, 'rejected'::text]))),
    CONSTRAINT publish_testers_kind_check CHECK ((kind = ANY (ARRAY['human'::text, 'ai'::text]))),
    CONSTRAINT publish_testers_status_check CHECK ((status = ANY (ARRAY['testing'::text, 'organizing'::text, 'ready'::text, 'failed'::text])))
);

CREATE TABLE publishes (
    id text NOT NULL,
    tenant_id text NOT NULL,
    box_id text NOT NULL,
    humans integer NOT NULL,
    reward_kind text NOT NULL,
    reward_amount integer DEFAULT 0 NOT NULL,
    ais integer NOT NULL,
    ai_auto boolean DEFAULT false NOT NULL,
    report_mode text NOT NULL,
    held integer DEFAULT 0 NOT NULL,
    short_url text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    closed_at timestamp with time zone,
    CONSTRAINT publishes_ais_check CHECK (((ais >= 0) AND (ais <= 10))),
    CONSTRAINT publishes_check CHECK (((humans + ais) > 0)),
    CONSTRAINT publishes_check1 CHECK (((reward_kind = 'none'::text) = (reward_amount = 0))),
    CONSTRAINT publishes_held_check CHECK ((held >= 0)),
    CONSTRAINT publishes_humans_check CHECK (((humans >= 0) AND (humans <= 100))),
    CONSTRAINT publishes_report_mode_check CHECK ((report_mode = ANY (ARRAY['pick'::text, 'direct'::text]))),
    CONSTRAINT publishes_reward_amount_check CHECK ((reward_amount >= 0)),
    CONSTRAINT publishes_reward_kind_check CHECK ((reward_kind = ANY (ARRAY['none'::text, 'points'::text, 'cash'::text])))
);

CREATE TABLE push_devices (
    token text NOT NULL,
    tenant_id text NOT NULL,
    platform text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    locale text DEFAULT ''::text NOT NULL
);

CREATE TABLE relay_viewers (
    id text NOT NULL,
    box_id text NOT NULL,
    seen_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE replay_renders (
    id text NOT NULL,
    tenant_id text NOT NULL,
    key_id text DEFAULT ''::text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    request jsonb NOT NULL,
    box_id text,
    error text DEFAULT ''::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    duration_sec double precision,
    bytes bigint,
    lease_owner text DEFAULT ''::text NOT NULL,
    lease_until timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT replay_renders_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'rendering'::text, 'uploading'::text, 'done'::text, 'failed'::text])))
);

CREATE TABLE retired_designs (
    id text NOT NULL,
    tenant_id text NOT NULL,
    images jsonb DEFAULT '[]'::jsonb NOT NULL
);

CREATE TABLE review_wake_rounds (
    tenant_id text NOT NULL,
    id text NOT NULL,
    box_ids text[] NOT NULL,
    ready_box_ids text[] DEFAULT '{}'::text[] NOT NULL,
    failed jsonb DEFAULT '{}'::jsonb NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    done_at timestamp with time zone,
    notified_at timestamp with time zone,
    hold_until timestamp with time zone NOT NULL
);

CREATE TABLE reviews (
    id text NOT NULL,
    box_id text NOT NULL,
    tenant_id text NOT NULL,
    status text NOT NULL,
    what text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    closed_at timestamp with time zone,
    shot_key text DEFAULT ''::text NOT NULL,
    screen boolean DEFAULT false NOT NULL,
    agent_id text DEFAULT ''::text NOT NULL,
    url text DEFAULT ''::text NOT NULL,
    opened_at timestamp with time zone,
    opened_via text DEFAULT ''::text NOT NULL,
    emailed_at timestamp with time zone,
    closed_by text DEFAULT ''::text NOT NULL,
    closed_why text DEFAULT ''::text NOT NULL,
    short_url text DEFAULT ''::text NOT NULL,
    CONSTRAINT reviews_check CHECK (((status = 'waiting'::text) = (closed_at IS NULL))),
    CONSTRAINT reviews_status_check CHECK ((status = ANY (ARRAY['waiting'::text, 'done'::text, 'superseded'::text, 'cancelled'::text])))
);

CREATE TABLE secrets (
    tenant_id text NOT NULL,
    name text NOT NULL,
    ciphertext bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT secrets_name_check CHECK ((name ~ '^[A-Z][A-Z0-9_]{0,127}$'::text))
);

CREATE TABLE takeovers (
    id text NOT NULL,
    box_id text NOT NULL,
    tenant_id text NOT NULL,
    status text NOT NULL,
    note text DEFAULT ''::text NOT NULL,
    return_note text DEFAULT ''::text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    taken_at timestamp with time zone,
    returned_at timestamp with time zone,
    by_human boolean DEFAULT false NOT NULL,
    return_check text DEFAULT ''::text NOT NULL,
    viewer_seen_at timestamp with time zone,
    CONSTRAINT takeovers_check CHECK (((status <> 'waiting'::text) OR (taken_at IS NULL))),
    CONSTRAINT takeovers_check1 CHECK (((status <> ALL (ARRAY['active'::text, 'returned'::text])) OR (taken_at IS NOT NULL))),
    CONSTRAINT takeovers_check2 CHECK (((status = 'returned'::text) = (returned_at IS NOT NULL))),
    CONSTRAINT takeovers_status_check CHECK ((status = ANY (ARRAY['waiting'::text, 'active'::text, 'returned'::text, 'expired'::text, 'cancelled'::text])))
);

CREATE TABLE tenant_aws (
    tenant_id text NOT NULL,
    external_id text NOT NULL,
    role_arn text DEFAULT ''::text NOT NULL,
    verified_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE tenants (
    id text NOT NULL,
    github_user_id bigint,
    github_login text DEFAULT ''::text NOT NULL,
    email text DEFAULT ''::text NOT NULL,
    avatar_url text DEFAULT ''::text NOT NULL,
    plan text DEFAULT 'free'::text NOT NULL,
    stripe_customer_id text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    language text DEFAULT ''::text NOT NULL,
    deleted_at timestamp with time zone,
    display_name text DEFAULT ''::text NOT NULL,
    review_prompted_at timestamp with time zone,
    screen_orientation text DEFAULT ''::text NOT NULL,
    member_plan text DEFAULT ''::text NOT NULL,
    review_email_off boolean DEFAULT false NOT NULL,
    storage_bytes bigint DEFAULT 0 NOT NULL,
    storage_changed_until timestamp with time zone,
    storage_measured_at timestamp with time zone,
    twin_off boolean DEFAULT false NOT NULL,
    CONSTRAINT tenants_language_check CHECK ((language = ANY (ARRAY[''::text, 'en'::text, 'zh-Hant'::text, 'ja'::text, 'ko'::text, 'vi'::text]))),
    CONSTRAINT tenants_member_plan_check CHECK ((member_plan = ANY (ARRAY[''::text, 'free'::text, 'pro'::text, 'max'::text, 'business'::text, 'enterprise'::text]))),
    CONSTRAINT tenants_plan_check CHECK ((plan = ANY (ARRAY['free'::text, 'pro'::text, 'max'::text]))),
    CONSTRAINT tenants_screen_orientation_check CHECK ((screen_orientation = ANY (ARRAY[''::text, 'portrait'::text, 'landscape'::text])))
);

CREATE TABLE twin_corpus (
    id text NOT NULL,
    tenant_id text NOT NULL,
    kind text NOT NULL,
    text text NOT NULL,
    replied_to text DEFAULT ''::text NOT NULL,
    box_id text DEFAULT ''::text NOT NULL,
    design_id text DEFAULT ''::text NOT NULL,
    conversation text DEFAULT ''::text NOT NULL,
    client text DEFAULT ''::text NOT NULL,
    source text DEFAULT ''::text NOT NULL,
    said_at timestamp with time zone DEFAULT now() NOT NULL,
    hash text NOT NULL,
    read_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    report_id text DEFAULT ''::text NOT NULL,
    CONSTRAINT twin_corpus_kind_check CHECK ((kind = ANY (ARRAY['reply'::text, 'report'::text, 'removed'::text])))
);

CREATE TABLE twin_findings (
    id text NOT NULL,
    review_id text NOT NULL,
    "position" integer NOT NULL,
    step integer NOT NULL,
    text text NOT NULL,
    image_key text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    shown_at timestamp with time zone,
    outcome text DEFAULT ''::text NOT NULL,
    CONSTRAINT twin_findings_outcome_check CHECK ((outcome = ANY (ARRAY[''::text, 'sent'::text, 'removed'::text])))
);

CREATE TABLE twin_notes (
    id text NOT NULL,
    tenant_id text NOT NULL,
    corpus_id text NOT NULL,
    "position" integer DEFAULT 0 NOT NULL,
    part text NOT NULL,
    did text DEFAULT ''::text NOT NULL,
    saw text NOT NULL,
    want text DEFAULT ''::text NOT NULL,
    quote text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    profiled_at timestamp with time zone,
    rule_id text,
    CONSTRAINT twin_notes_part_check CHECK ((part = ANY (ARRAY['catch'::text, 'like'::text, 'verdict'::text, 'removed'::text])))
);

CREATE TABLE twin_rules (
    id text NOT NULL,
    tenant_id text NOT NULL,
    part text DEFAULT ''::text NOT NULL,
    "position" integer DEFAULT 0 NOT NULL,
    text text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone
);

CREATE TABLE twin_runs (
    review_id text NOT NULL,
    tenant_id text NOT NULL,
    box_id text NOT NULL,
    status text NOT NULL,
    steps jsonb DEFAULT '[]'::jsonb NOT NULL,
    error text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT twin_runs_status_check CHECK ((status = ANY (ARRAY['testing'::text, 'ready'::text, 'failed'::text])))
);

CREATE TABLE usage_events (
    id bigint NOT NULL,
    tenant_id text NOT NULL,
    box_id text,
    kind text NOT NULL,
    quantity numeric(20,6) NOT NULL,
    unit text NOT NULL,
    cost_usd numeric(14,8) NOT NULL,
    credits numeric(14,4) NOT NULL,
    at timestamp with time zone NOT NULL,
    CONSTRAINT usage_events_box_id_check CHECK ((((kind !~~ 'box\_%'::text) AND (kind <> 'egress_ip'::text)) OR (box_id IS NOT NULL))),
    CONSTRAINT usage_events_cost_usd_check CHECK ((cost_usd >= (0)::numeric)),
    CONSTRAINT usage_events_credits_check CHECK ((credits >= (0)::numeric)),
    CONSTRAINT usage_events_kind_check CHECK ((kind = ANY (ARRAY['box_runtime_spot'::text, 'box_runtime_on_demand'::text, 'box_runtime_microvm'::text, 'box_egress'::text, 'log_write'::text, 'log_storage'::text, 'artifact_storage'::text, 'device_runtime_android'::text, 'device_runtime_ios'::text, 'egress_ip'::text]))),
    CONSTRAINT usage_events_kind_unit_check CHECK ((((kind = ANY (ARRAY['box_runtime_spot'::text, 'box_runtime_on_demand'::text, 'box_runtime_microvm'::text, 'device_runtime_android'::text, 'device_runtime_ios'::text, 'egress_ip'::text])) AND (unit = 'minute'::text)) OR ((kind = ANY (ARRAY['box_egress'::text, 'log_write'::text])) AND (unit = 'byte'::text)) OR ((kind = ANY (ARRAY['log_storage'::text, 'artifact_storage'::text])) AND (unit = 'byte_hour'::text)))),
    CONSTRAINT usage_events_quantity_check CHECK ((quantity >= (0)::numeric)),
    CONSTRAINT usage_events_unit_check CHECK ((unit = ANY (ARRAY['minute'::text, 'byte'::text, 'byte_hour'::text])))
);

CREATE SEQUENCE usage_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE usage_events_id_seq OWNED BY usage_events.id;

ALTER TABLE ONLY direct_use_charge
    ADD CONSTRAINT direct_use_charge_pkey PRIMARY KEY (only_row);

ALTER TABLE ONLY box_events ALTER COLUMN id SET DEFAULT nextval('box_events_id_seq'::regclass);

ALTER TABLE ONLY box_messages ALTER COLUMN id SET DEFAULT nextval('box_messages_id_seq'::regclass);

ALTER TABLE ONLY feedback ALTER COLUMN id SET DEFAULT nextval('feedback_id_seq'::regclass);

ALTER TABLE ONLY usage_events ALTER COLUMN id SET DEFAULT nextval('usage_events_id_seq'::regclass);

ALTER TABLE ONLY agents
    ADD CONSTRAINT agents_pkey PRIMARY KEY (tenant_id, id);

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_key_hash_key UNIQUE (key_hash);

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_pkey PRIMARY KEY (id);

ALTER TABLE ONLY box_demand
    ADD CONSTRAINT box_demand_pkey PRIMARY KEY (size, features);

ALTER TABLE ONLY box_egress
    ADD CONSTRAINT box_egress_pkey PRIMARY KEY (box_id);

ALTER TABLE ONLY box_events
    ADD CONSTRAINT box_events_pkey PRIMARY KEY (id);

ALTER TABLE ONLY box_messages
    ADD CONSTRAINT box_messages_pkey PRIMARY KEY (id);

ALTER TABLE ONLY box_url_access
    ADD CONSTRAINT box_url_access_pkey PRIMARY KEY (tenant_id);

ALTER TABLE ONLY box_versions
    ADD CONSTRAINT box_versions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY box_versions
    ADD CONSTRAINT box_versions_tenant_id_service_label_key UNIQUE (tenant_id, service, label);

ALTER TABLE ONLY boxes
    ADD CONSTRAINT boxes_box_token_key UNIQUE (box_token);

ALTER TABLE ONLY boxes
    ADD CONSTRAINT boxes_pkey PRIMARY KEY (id);

ALTER TABLE ONLY boxes
    ADD CONSTRAINT boxes_scene_host_key UNIQUE (scene_host);

ALTER TABLE ONLY build_artifacts
    ADD CONSTRAINT build_artifacts_pkey PRIMARY KEY (tenant_id, fingerprint);

ALTER TABLE ONLY capacity_waits
    ADD CONSTRAINT capacity_waits_pkey PRIMARY KEY (wait_key);

ALTER TABLE ONLY design_versions
    ADD CONSTRAINT design_versions_design_id_version_key UNIQUE (design_id, version);

ALTER TABLE ONLY design_versions
    ADD CONSTRAINT design_versions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY designs
    ADD CONSTRAINT designs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY designs
    ADD CONSTRAINT designs_tenant_id_kind_topic_key UNIQUE (tenant_id, kind, topic);

ALTER TABLE ONLY device_hosts
    ADD CONSTRAINT device_hosts_pkey PRIMARY KEY (host_id);

ALTER TABLE ONLY devices
    ADD CONSTRAINT devices_pkey PRIMARY KEY (id);

ALTER TABLE ONLY egress_gateways
    ADD CONSTRAINT egress_gateways_pkey PRIMARY KEY (id);

ALTER TABLE ONLY egress_ip_meter
    ADD CONSTRAINT egress_ip_meter_pkey PRIMARY KEY (tenant_id, resource_id);

ALTER TABLE ONLY egress_ips
    ADD CONSTRAINT egress_ips_pkey PRIMARY KEY (allocation_id);

ALTER TABLE ONLY env_connection_endpoints
    ADD CONSTRAINT env_connection_endpoints_pkey PRIMARY KEY (connection_id, host, port);

ALTER TABLE ONLY env_connection_sessions
    ADD CONSTRAINT env_connection_sessions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY env_connections
    ADD CONSTRAINT env_connections_environment_id_name_key UNIQUE (environment_id, name);

ALTER TABLE ONLY env_connections
    ADD CONSTRAINT env_connections_pkey PRIMARY KEY (id);

ALTER TABLE ONLY env_connections
    ADD CONSTRAINT env_connections_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY env_services
    ADD CONSTRAINT env_services_pkey PRIMARY KEY (environment_id, name);

ALTER TABLE ONLY environments
    ADD CONSTRAINT environments_pkey PRIMARY KEY (id);

ALTER TABLE ONLY environments
    ADD CONSTRAINT environments_tenant_id_name_key UNIQUE (tenant_id, name);

ALTER TABLE ONLY feedback_card_sends
    ADD CONSTRAINT feedback_card_sends_pkey PRIMARY KEY (message_id);

ALTER TABLE ONLY feedback_cards
    ADD CONSTRAINT feedback_cards_pkey PRIMARY KEY (tenant_id, review_id);

ALTER TABLE ONLY feedback_consumers
    ADD CONSTRAINT feedback_consumers_pkey PRIMARY KEY (tenant_id, consumer_id);

ALTER TABLE ONLY feedback_dispatches
    ADD CONSTRAINT feedback_dispatches_pkey PRIMARY KEY (message_id);

ALTER TABLE ONLY feedback_dispatches
    ADD CONSTRAINT feedback_dispatches_tenant_id_box_id_report_id_key UNIQUE (tenant_id, box_id, report_id);

ALTER TABLE ONLY feedback_dispatches
    ADD CONSTRAINT feedback_dispatches_tenant_id_event_id_key UNIQUE (tenant_id, event_id);

ALTER TABLE ONLY feedback
    ADD CONSTRAINT feedback_pkey PRIMARY KEY (id);

ALTER TABLE ONLY feedback_review_bindings
    ADD CONSTRAINT feedback_review_bindings_consumer_review_key UNIQUE (tenant_id, consumer_id, review_id);

ALTER TABLE ONLY feedback_review_bindings
    ADD CONSTRAINT feedback_review_bindings_pkey PRIMARY KEY (tenant_id, review_id);

ALTER TABLE ONLY hosts
    ADD CONSTRAINT hosts_pkey PRIMARY KEY (host_id);

ALTER TABLE ONLY member_bindings
    ADD CONSTRAINT member_bindings_member_id_key UNIQUE (member_id);

ALTER TABLE ONLY member_bindings
    ADD CONSTRAINT member_bindings_pkey PRIMARY KEY (tenant_id);

ALTER TABLE ONLY oauth_clients
    ADD CONSTRAINT oauth_clients_pkey PRIMARY KEY (client_id);

ALTER TABLE ONLY oauth_codes
    ADD CONSTRAINT oauth_codes_pkey PRIMARY KEY (code_hash);

ALTER TABLE ONLY oauth_grants
    ADD CONSTRAINT oauth_grants_pkey PRIMARY KEY (id);

ALTER TABLE ONLY oauth_refresh_tokens
    ADD CONSTRAINT oauth_refresh_tokens_pkey PRIMARY KEY (token_hash);

ALTER TABLE ONLY oauth_requests
    ADD CONSTRAINT oauth_requests_pkey PRIMARY KEY (id);

ALTER TABLE ONLY oidc_keys
    ADD CONSTRAINT oidc_keys_pkey PRIMARY KEY (kid);

ALTER TABLE ONLY persist_folders
    ADD CONSTRAINT persist_folders_pkey PRIMARY KEY (tenant_id, name);

ALTER TABLE ONLY publish_findings
    ADD CONSTRAINT publish_findings_pkey PRIMARY KEY (id);

ALTER TABLE ONLY publish_findings
    ADD CONSTRAINT publish_findings_tester_id_report_no_position_key UNIQUE (tester_id, report_no, "position");

ALTER TABLE ONLY publish_testers
    ADD CONSTRAINT publish_testers_pkey PRIMARY KEY (id);

ALTER TABLE ONLY publishes
    ADD CONSTRAINT publishes_pkey PRIMARY KEY (id);

ALTER TABLE ONLY push_devices
    ADD CONSTRAINT push_devices_pkey PRIMARY KEY (token);

ALTER TABLE ONLY relay_viewers
    ADD CONSTRAINT relay_viewers_pkey PRIMARY KEY (id);

ALTER TABLE ONLY replay_renders
    ADD CONSTRAINT replay_renders_pkey PRIMARY KEY (id);

ALTER TABLE ONLY retired_designs
    ADD CONSTRAINT retired_designs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY review_wake_rounds
    ADD CONSTRAINT review_wake_rounds_pkey PRIMARY KEY (tenant_id);

ALTER TABLE ONLY reviews
    ADD CONSTRAINT reviews_pkey PRIMARY KEY (id);

ALTER TABLE ONLY secrets
    ADD CONSTRAINT secrets_pkey PRIMARY KEY (tenant_id, name);

ALTER TABLE ONLY takeovers
    ADD CONSTRAINT takeovers_pkey PRIMARY KEY (id);

ALTER TABLE ONLY tenant_aws
    ADD CONSTRAINT tenant_aws_pkey PRIMARY KEY (tenant_id);

ALTER TABLE ONLY tenants
    ADD CONSTRAINT tenants_github_user_id_key UNIQUE (github_user_id);

ALTER TABLE ONLY tenants
    ADD CONSTRAINT tenants_pkey PRIMARY KEY (id);

ALTER TABLE ONLY twin_corpus
    ADD CONSTRAINT twin_corpus_pkey PRIMARY KEY (id);

ALTER TABLE ONLY twin_corpus
    ADD CONSTRAINT twin_corpus_tenant_id_hash_key UNIQUE (tenant_id, hash);

ALTER TABLE ONLY twin_findings
    ADD CONSTRAINT twin_findings_pkey PRIMARY KEY (id);

ALTER TABLE ONLY twin_notes
    ADD CONSTRAINT twin_notes_pkey PRIMARY KEY (id);

ALTER TABLE ONLY twin_rules
    ADD CONSTRAINT twin_rules_pkey PRIMARY KEY (id);

ALTER TABLE ONLY twin_runs
    ADD CONSTRAINT twin_runs_pkey PRIMARY KEY (review_id);

ALTER TABLE ONLY usage_events
    ADD CONSTRAINT usage_events_pkey PRIMARY KEY (id);

CREATE INDEX agents_last_seen_idx ON agents USING btree (last_seen_at);

CREATE INDEX api_keys_grant_id_idx ON api_keys USING btree (grant_id) WHERE (grant_id IS NOT NULL);

CREATE INDEX api_keys_tenant_id_idx ON api_keys USING btree (tenant_id);

CREATE INDEX box_events_at ON box_events USING btree (at);

CREATE INDEX box_events_box_at ON box_events USING btree (box_id, at DESC);

CREATE INDEX box_events_media ON box_events USING btree (box_id, at) WHERE (media IS NOT NULL);

CREATE INDEX box_events_repo ON box_events USING btree (box_id, repo) WHERE (repo IS NOT NULL);

CREATE INDEX box_events_target ON box_events USING btree (box_id, target) WHERE (target IS NOT NULL);

CREATE INDEX box_events_tenant_media ON box_events USING btree (tenant_id, at) WHERE (media IS NOT NULL);

CREATE INDEX box_messages_box_at ON box_messages USING btree (box_id, at DESC);

CREATE INDEX box_messages_design_pending ON box_messages USING btree (tenant_id, at, id) WHERE ((design_id IS NOT NULL) AND (sender = 'human'::text) AND (delivered_at IS NULL));

CREATE UNIQUE INDEX box_messages_design_report_id ON box_messages USING btree (tenant_id, design_id, report_id) WHERE ((design_id IS NOT NULL) AND (report_id IS NOT NULL));

CREATE INDEX box_messages_pending ON box_messages USING btree (box_id) WHERE ((sender = 'human'::text) AND (delivered_at IS NULL));

CREATE INDEX box_messages_pending_review_idx ON box_messages USING btree (tenant_id, ((report ->> 'reviewId'::text)), at, id) WHERE ((sender = 'human'::text) AND (report_id IS NOT NULL) AND (delivered_at IS NULL));

CREATE UNIQUE INDEX box_messages_report_id ON box_messages USING btree (tenant_id, box_id, report_id) WHERE (report_id IS NOT NULL);

CREATE INDEX box_messages_tenant_nudged_idx ON box_messages USING btree (tenant_id, nudged_at) WHERE (nudged_at IS NOT NULL);

CREATE INDEX box_messages_undelivered_report_idx ON box_messages USING btree (at) WHERE ((sender = 'human'::text) AND (report_id IS NOT NULL) AND (delivered_at IS NULL) AND (nudged_at IS NULL));

CREATE INDEX box_versions_tenant_service_idx ON box_versions USING btree (tenant_id, service, created_at DESC);

CREATE INDEX boxes_cold ON boxes USING btree (tenant_id, last_used_at) WHERE (cold_uri <> ''::text);

CREATE UNIQUE INDEX boxes_instance_id_key ON boxes USING btree (instance_id) WHERE (instance_id <> ''::text);

CREATE INDEX boxes_microvm_claimed_idx ON boxes USING btree (claimed_at) WHERE ((placement_kind = 'microvm'::text) AND (claimed_at IS NOT NULL));

CREATE INDEX boxes_status_idx ON boxes USING btree (status);

CREATE INDEX boxes_tenant_project_idx ON boxes USING btree (tenant_id, lower(project), created_at) WHERE (project <> ''::text);

CREATE INDEX boxes_tenant_status_idx ON boxes USING btree (tenant_id, status);

CREATE INDEX boxes_warm_idx ON boxes USING btree (size, created_at) WHERE ((status = 'spare'::text) AND (placement_kind = 'microvm'::text));

CREATE INDEX build_artifacts_lru ON build_artifacts USING btree (tenant_id, last_used_at);

CREATE INDEX capacity_waits_last_at_idx ON capacity_waits USING btree (last_at);

CREATE INDEX design_versions_tenant_created_idx ON design_versions USING btree (tenant_id, created_at DESC);

CREATE INDEX designs_box_idx ON designs USING btree (box_id) WHERE (box_id IS NOT NULL);

CREATE INDEX designs_tenant_updated_idx ON designs USING btree (tenant_id, updated_at DESC);

CREATE INDEX device_hosts_state_idx ON device_hosts USING btree (state);

CREATE INDEX devices_box_idx ON devices USING btree (box_id) WHERE (status = ANY (ARRAY['starting'::text, 'ready'::text, 'freezing'::text, 'frozen'::text, 'thawing'::text, 'releasing'::text]));

CREATE INDEX devices_host_idx ON devices USING btree (host_id) WHERE (status = ANY (ARRAY['starting'::text, 'ready'::text, 'freezing'::text, 'frozen'::text, 'thawing'::text, 'releasing'::text]));

CREATE INDEX devices_tenant_idx ON devices USING btree (tenant_id, created_at DESC);

CREATE INDEX devices_wanted_idx ON devices USING btree (wanted_at) WHERE (wanted_at IS NOT NULL);

CREATE UNIQUE INDEX egress_gateways_one_booting ON egress_gateways USING btree (region) WHERE (state = 'booting'::text);

CREATE UNIQUE INDEX egress_ips_box ON egress_ips USING btree (box_id) WHERE (box_id IS NOT NULL);

CREATE UNIQUE INDEX egress_ips_gateway_slot ON egress_ips USING btree (gateway_id, private_ip) WHERE ((released_at IS NULL) AND (gateway_id <> ''::text));

CREATE UNIQUE INDEX egress_ips_public_active ON egress_ips USING btree (public_ip) WHERE (released_at IS NULL);

CREATE UNIQUE INDEX egress_ips_tenant_resource_active ON egress_ips USING btree (tenant_id, resource_id) WHERE (released_at IS NULL);

CREATE INDEX env_connection_sessions_connection ON env_connection_sessions USING btree (connection_id, heartbeat_at);

CREATE INDEX feedback_at ON feedback USING btree (at DESC);

CREATE INDEX feedback_card_sends_tenant_idx ON feedback_card_sends USING btree (tenant_id, review_id);

CREATE INDEX feedback_cards_created_idx ON feedback_cards USING btree (created_at);

CREATE INDEX feedback_dispatches_leased_consumer_idx ON feedback_dispatches USING btree (tenant_id, consumer_id, lease_expires_at) WHERE (state = 'leased'::text);

CREATE INDEX feedback_status_at ON feedback USING btree (status, at DESC);

CREATE INDEX hosts_state_idx ON hosts USING btree (state);

CREATE INDEX oauth_codes_tenant_id_idx ON oauth_codes USING btree (tenant_id);

CREATE INDEX oauth_grants_tenant_id_idx ON oauth_grants USING btree (tenant_id);

CREATE INDEX oauth_refresh_tokens_grant_id_idx ON oauth_refresh_tokens USING btree (grant_id);

CREATE INDEX persist_folders_box_idx ON persist_folders USING btree (box_id) WHERE (box_id IS NOT NULL);

CREATE UNIQUE INDEX publish_testers_person ON publish_testers USING btree (publish_id, guest_key) WHERE (kind = 'human'::text);

CREATE INDEX publish_testers_publish ON publish_testers USING btree (publish_id, created_at);

CREATE INDEX publish_testers_working ON publish_testers USING btree (updated_at) WHERE (status = ANY (ARRAY['testing'::text, 'organizing'::text]));

CREATE UNIQUE INDEX publishes_open_box ON publishes USING btree (box_id) WHERE (closed_at IS NULL);

CREATE INDEX publishes_tenant_box ON publishes USING btree (tenant_id, box_id, created_at DESC);

CREATE INDEX push_devices_tenant_idx ON push_devices USING btree (tenant_id);

CREATE INDEX relay_viewers_box_idx ON relay_viewers USING btree (box_id);

CREATE INDEX replay_renders_open_idx ON replay_renders USING btree (created_at) WHERE (state = ANY (ARRAY['pending'::text, 'rendering'::text, 'uploading'::text]));

CREATE INDEX replay_renders_tenant_idx ON replay_renders USING btree (tenant_id, created_at DESC);

CREATE INDEX review_wake_rounds_open ON review_wake_rounds USING btree (started_at) WHERE (done_at IS NULL);

CREATE UNIQUE INDEX reviews_box_waiting_key ON reviews USING btree (box_id) WHERE (status = 'waiting'::text);

CREATE UNIQUE INDEX reviews_tenant_box_id_key ON reviews USING btree (tenant_id, box_id, id);

CREATE INDEX reviews_tenant_emailed_idx ON reviews USING btree (tenant_id, emailed_at) WHERE (emailed_at IS NOT NULL);

CREATE INDEX reviews_tenant_waiting_idx ON reviews USING btree (tenant_id) WHERE (status = 'waiting'::text);

CREATE INDEX reviews_waiting_unopened_idx ON reviews USING btree (created_at) WHERE ((status = 'waiting'::text) AND (opened_at IS NULL) AND (emailed_at IS NULL));

CREATE INDEX takeovers_box_idx ON takeovers USING btree (box_id);

CREATE UNIQUE INDEX takeovers_box_open_key ON takeovers USING btree (box_id) WHERE (status = ANY (ARRAY['waiting'::text, 'active'::text]));

CREATE INDEX takeovers_tenant_created_idx ON takeovers USING btree (tenant_id, created_at DESC);

CREATE UNIQUE INDEX tenants_stripe_customer_id_key ON tenants USING btree (stripe_customer_id) WHERE (stripe_customer_id <> ''::text);

CREATE INDEX twin_corpus_design ON twin_corpus USING btree (tenant_id, design_id, said_at) WHERE (design_id <> ''::text);

CREATE INDEX twin_corpus_line ON twin_corpus USING btree (tenant_id, box_id, said_at) WHERE (box_id <> ''::text);

CREATE INDEX twin_corpus_unread ON twin_corpus USING btree (tenant_id, kind, said_at DESC) WHERE (read_at IS NULL);

CREATE INDEX twin_findings_review ON twin_findings USING btree (review_id, "position");

CREATE INDEX twin_notes_corpus ON twin_notes USING btree (corpus_id);

CREATE INDEX twin_notes_rule ON twin_notes USING btree (rule_id) WHERE (rule_id <> ''::text);

CREATE INDEX twin_notes_tenant ON twin_notes USING btree (tenant_id);

CREATE INDEX twin_rules_tenant ON twin_rules USING btree (tenant_id, created_at) WHERE (deleted_at IS NULL);

CREATE INDEX twin_runs_box ON twin_runs USING btree (tenant_id, box_id, created_at DESC);

CREATE UNIQUE INDEX usage_events_artifact_storage_key ON usage_events USING btree (tenant_id, at) WHERE ((kind = 'artifact_storage'::text) AND (box_id IS NULL));

CREATE UNIQUE INDEX usage_events_box_kind_at_key ON usage_events USING btree (box_id, kind, at) WHERE (box_id IS NOT NULL);

CREATE INDEX usage_events_tenant_at_idx ON usage_events USING btree (tenant_id, at DESC);

CREATE TRIGGER boxes_pin_egress_allocation BEFORE INSERT OR UPDATE OF egress, egress_id, egress_allocation_id ON boxes FOR EACH ROW EXECUTE FUNCTION bind_box_egress_allocation();

CREATE TRIGGER design_versions_drop_feedback_bindings AFTER DELETE ON design_versions FOR EACH ROW EXECUTE FUNCTION feedback_bindings_drop_with_design();

CREATE TRIGGER feedback_review_bindings_target BEFORE INSERT OR UPDATE ON feedback_review_bindings FOR EACH ROW EXECUTE FUNCTION feedback_binding_target_exists();

CREATE TRIGGER reviews_drop_feedback_bindings AFTER DELETE ON reviews FOR EACH ROW EXECUTE FUNCTION feedback_bindings_drop_with_target();

CREATE TRIGGER usage_events_charge_employee_only BEFORE INSERT ON usage_events FOR EACH ROW EXECUTE FUNCTION usage_events_charge_employee_only();

ALTER TABLE ONLY agents
    ADD CONSTRAINT agents_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY box_egress
    ADD CONSTRAINT box_egress_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id) ON DELETE CASCADE;

ALTER TABLE ONLY box_messages
    ADD CONSTRAINT box_messages_design_id_fkey FOREIGN KEY (design_id) REFERENCES designs(id) ON DELETE CASCADE;

ALTER TABLE ONLY box_url_access
    ADD CONSTRAINT box_url_access_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY box_versions
    ADD CONSTRAINT box_versions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY boxes
    ADD CONSTRAINT boxes_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY design_versions
    ADD CONSTRAINT design_versions_design_id_fkey FOREIGN KEY (design_id) REFERENCES designs(id) ON DELETE CASCADE;

ALTER TABLE ONLY design_versions
    ADD CONSTRAINT design_versions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY designs
    ADD CONSTRAINT designs_box_id_fkey1 FOREIGN KEY (box_id) REFERENCES boxes(id) ON DELETE SET NULL;

ALTER TABLE ONLY designs
    ADD CONSTRAINT designs_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY devices
    ADD CONSTRAINT devices_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id);

ALTER TABLE ONLY devices
    ADD CONSTRAINT devices_host_id_fkey FOREIGN KEY (host_id) REFERENCES device_hosts(host_id);

ALTER TABLE ONLY devices
    ADD CONSTRAINT devices_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY egress_ip_meter
    ADD CONSTRAINT egress_ip_meter_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE;

ALTER TABLE ONLY egress_ips
    ADD CONSTRAINT egress_ips_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id);

ALTER TABLE ONLY egress_ips
    ADD CONSTRAINT egress_ips_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY env_connection_endpoints
    ADD CONSTRAINT env_connection_endpoints_connection_id_fkey FOREIGN KEY (connection_id) REFERENCES env_connections(id) ON DELETE CASCADE;

ALTER TABLE ONLY env_connection_sessions
    ADD CONSTRAINT env_connection_sessions_connection_id_fkey FOREIGN KEY (connection_id) REFERENCES env_connections(id) ON DELETE CASCADE;

ALTER TABLE ONLY env_connections
    ADD CONSTRAINT env_connections_environment_id_fkey FOREIGN KEY (environment_id) REFERENCES environments(id) ON DELETE CASCADE;

ALTER TABLE ONLY env_connections
    ADD CONSTRAINT env_connections_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY env_services
    ADD CONSTRAINT env_services_environment_id_fkey FOREIGN KEY (environment_id) REFERENCES environments(id) ON DELETE CASCADE;

ALTER TABLE ONLY environments
    ADD CONSTRAINT environments_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY feedback_card_sends
    ADD CONSTRAINT feedback_card_sends_message_id_fkey FOREIGN KEY (message_id) REFERENCES box_messages(id) ON DELETE CASCADE;

ALTER TABLE ONLY feedback_consumers
    ADD CONSTRAINT feedback_consumers_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE;

ALTER TABLE ONLY feedback_dispatches
    ADD CONSTRAINT feedback_dispatches_binding_fkey FOREIGN KEY (tenant_id, consumer_id, review_id) REFERENCES feedback_review_bindings(tenant_id, consumer_id, review_id) ON DELETE CASCADE;

ALTER TABLE ONLY feedback_dispatches
    ADD CONSTRAINT feedback_dispatches_message_id_fkey FOREIGN KEY (message_id) REFERENCES box_messages(id) ON DELETE CASCADE;

ALTER TABLE ONLY feedback_review_bindings
    ADD CONSTRAINT feedback_review_bindings_tenant_id_consumer_id_fkey FOREIGN KEY (tenant_id, consumer_id) REFERENCES feedback_consumers(tenant_id, consumer_id) ON DELETE CASCADE;

ALTER TABLE ONLY member_bindings
    ADD CONSTRAINT member_bindings_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY oauth_codes
    ADD CONSTRAINT oauth_codes_client_id_fkey FOREIGN KEY (client_id) REFERENCES oauth_clients(client_id);

ALTER TABLE ONLY oauth_codes
    ADD CONSTRAINT oauth_codes_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY oauth_grants
    ADD CONSTRAINT oauth_grants_client_id_fkey FOREIGN KEY (client_id) REFERENCES oauth_clients(client_id);

ALTER TABLE ONLY oauth_grants
    ADD CONSTRAINT oauth_grants_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY oauth_refresh_tokens
    ADD CONSTRAINT oauth_refresh_tokens_grant_id_fkey FOREIGN KEY (grant_id) REFERENCES oauth_grants(id);

ALTER TABLE ONLY oauth_requests
    ADD CONSTRAINT oauth_requests_client_id_fkey FOREIGN KEY (client_id) REFERENCES oauth_clients(client_id);

ALTER TABLE ONLY persist_folders
    ADD CONSTRAINT persist_folders_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id);

ALTER TABLE ONLY persist_folders
    ADD CONSTRAINT persist_folders_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY publish_findings
    ADD CONSTRAINT publish_findings_tester_id_fkey FOREIGN KEY (tester_id) REFERENCES publish_testers(id) ON DELETE CASCADE;

ALTER TABLE ONLY publish_testers
    ADD CONSTRAINT publish_testers_publish_id_fkey FOREIGN KEY (publish_id) REFERENCES publishes(id) ON DELETE CASCADE;

ALTER TABLE ONLY push_devices
    ADD CONSTRAINT push_devices_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE;

ALTER TABLE ONLY relay_viewers
    ADD CONSTRAINT relay_viewers_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id);

ALTER TABLE ONLY replay_renders
    ADD CONSTRAINT replay_renders_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id) ON DELETE SET NULL;

ALTER TABLE ONLY replay_renders
    ADD CONSTRAINT replay_renders_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY reviews
    ADD CONSTRAINT reviews_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id);

ALTER TABLE ONLY reviews
    ADD CONSTRAINT reviews_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY secrets
    ADD CONSTRAINT secrets_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY takeovers
    ADD CONSTRAINT takeovers_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id);

ALTER TABLE ONLY takeovers
    ADD CONSTRAINT takeovers_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY tenant_aws
    ADD CONSTRAINT tenant_aws_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

ALTER TABLE ONLY twin_findings
    ADD CONSTRAINT twin_findings_review_id_fkey FOREIGN KEY (review_id) REFERENCES twin_runs(review_id) ON DELETE CASCADE;

ALTER TABLE ONLY twin_notes
    ADD CONSTRAINT twin_notes_corpus_id_fkey FOREIGN KEY (corpus_id) REFERENCES twin_corpus(id) ON DELETE CASCADE;

ALTER TABLE ONLY usage_events
    ADD CONSTRAINT usage_events_box_id_fkey FOREIGN KEY (box_id) REFERENCES boxes(id);

ALTER TABLE ONLY usage_events
    ADD CONSTRAINT usage_events_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES tenants(id);

INSERT INTO direct_use_charge (only_row, charge_from) VALUES (true, '2026-12-17 16:00:00+00') ON CONFLICT DO NOTHING;
