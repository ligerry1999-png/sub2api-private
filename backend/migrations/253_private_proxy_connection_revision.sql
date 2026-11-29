-- Preserve existing probe observations when their timestamps still follow
-- the proxy revision known at upgrade.
ALTER TABLE proxies ADD COLUMN connection_changed_at TIMESTAMPTZ;
UPDATE proxies SET connection_changed_at = updated_at;
ALTER TABLE proxies
    ALTER COLUMN connection_changed_at SET DEFAULT clock_timestamp(),
    ALTER COLUMN connection_changed_at SET NOT NULL;

-- Track updates from both the current app and the rollback image.
CREATE FUNCTION set_proxy_connection_changed_at() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF ROW(NEW.protocol, NEW.host, NEW.port, COALESCE(NEW.username, ''), COALESCE(NEW.password, ''))
        IS DISTINCT FROM
        ROW(OLD.protocol, OLD.host, OLD.port, COALESCE(OLD.username, ''), COALESCE(OLD.password, '')) THEN
        NEW.connection_changed_at = GREATEST(clock_timestamp(), OLD.connection_changed_at + INTERVAL '1 microsecond');
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER proxies_track_connection_update
    BEFORE UPDATE OF protocol, host, port, username, password ON proxies
    FOR EACH ROW EXECUTE FUNCTION set_proxy_connection_changed_at();
