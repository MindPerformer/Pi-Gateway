package store

// The change index contains one small row per changed retained request. It is
// separate from immutable billing and is updated in the writer's transaction,
// including writes made by another gateway process or direct SQL maintenance.
const accountUsageCacheSchemaSQL = `
CREATE TABLE IF NOT EXISTS account_usage_versions (
 account_id INTEGER PRIMARY KEY,
 revision INTEGER NOT NULL DEFAULT 0,
 generation INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS account_usage_changes (
 usage_record_id INTEGER PRIMARY KEY REFERENCES usage_records(id) ON DELETE CASCADE,
 account_id INTEGER NOT NULL,
 revision INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_account_usage_changes ON account_usage_changes(account_id,revision);
CREATE TABLE IF NOT EXISTS usage_cache_metadata (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 settings_revision INTEGER NOT NULL DEFAULT 0
);
INSERT INTO usage_cache_metadata(singleton) VALUES(1) ON CONFLICT(singleton) DO NOTHING;
`

const sqliteAccountUsageCacheTriggers = `
CREATE TRIGGER IF NOT EXISTS usage_cache_insert AFTER INSERT ON usage_records
WHEN NEW.outcome<>'running' AND NEW.account_id>0 BEGIN
 INSERT INTO account_usage_versions(account_id,revision) VALUES(NEW.account_id,1)
 ON CONFLICT(account_id) DO UPDATE SET revision=revision+1;
 INSERT INTO account_usage_changes(usage_record_id,account_id,revision)
 SELECT NEW.id,NEW.account_id,revision FROM account_usage_versions WHERE account_id=NEW.account_id
 ON CONFLICT(usage_record_id) DO UPDATE SET account_id=excluded.account_id,revision=excluded.revision;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_update_old AFTER UPDATE ON usage_records
WHEN OLD.outcome<>'running' AND OLD.account_id>0 AND (NEW.account_id<>OLD.account_id OR NEW.outcome='running') BEGIN
 INSERT INTO account_usage_versions(account_id,revision,generation) VALUES(OLD.account_id,1,1)
 ON CONFLICT(account_id) DO UPDATE SET revision=revision+1,generation=generation+1;
 DELETE FROM account_usage_changes WHERE usage_record_id=OLD.id AND account_id=OLD.account_id;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_update AFTER UPDATE ON usage_records
WHEN NEW.outcome<>'running' AND NEW.account_id>0 BEGIN
 INSERT INTO account_usage_versions(account_id,revision) VALUES(NEW.account_id,1)
 ON CONFLICT(account_id) DO UPDATE SET revision=revision+1;
 INSERT INTO account_usage_changes(usage_record_id,account_id,revision)
 SELECT NEW.id,NEW.account_id,revision FROM account_usage_versions WHERE account_id=NEW.account_id
 ON CONFLICT(usage_record_id) DO UPDATE SET account_id=excluded.account_id,revision=excluded.revision;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_delete AFTER DELETE ON usage_records
WHEN OLD.outcome<>'running' AND OLD.account_id>0 BEGIN
 INSERT INTO account_usage_versions(account_id,revision,generation) VALUES(OLD.account_id,1,1)
 ON CONFLICT(account_id) DO UPDATE SET revision=revision+1,generation=generation+1;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_reprice_insert AFTER INSERT ON usage_repriced_costs BEGIN
 INSERT INTO account_usage_versions(account_id,revision,generation)
 SELECT account_id,1,1 FROM usage_records WHERE id=NEW.usage_record_id AND account_id>0
 ON CONFLICT(account_id) DO UPDATE SET revision=revision+1,generation=generation+1;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_reprice_update AFTER UPDATE ON usage_repriced_costs BEGIN
 INSERT INTO account_usage_versions(account_id,revision,generation)
 SELECT account_id,1,1 FROM usage_records WHERE id=NEW.usage_record_id AND account_id>0
 ON CONFLICT(account_id) DO UPDATE SET revision=revision+1,generation=generation+1;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_reprice_delete AFTER DELETE ON usage_repriced_costs BEGIN
 INSERT INTO account_usage_versions(account_id,revision,generation)
 SELECT account_id,1,1 FROM usage_records WHERE id=OLD.usage_record_id AND account_id>0
 ON CONFLICT(account_id) DO UPDATE SET revision=revision+1,generation=generation+1;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_settings_insert AFTER INSERT ON settings
WHEN NEW.key='settings.pricing_overrides_json' BEGIN
 UPDATE usage_cache_metadata SET settings_revision=settings_revision+1 WHERE singleton=1;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_settings_update AFTER UPDATE ON settings
WHEN NEW.key='settings.pricing_overrides_json' AND NEW.value<>OLD.value BEGIN
 UPDATE usage_cache_metadata SET settings_revision=settings_revision+1 WHERE singleton=1;
END;
CREATE TRIGGER IF NOT EXISTS usage_cache_settings_delete AFTER DELETE ON settings
WHEN OLD.key='settings.pricing_overrides_json' BEGIN
 UPDATE usage_cache_metadata SET settings_revision=settings_revision+1 WHERE singleton=1;
END;
`

// PostgreSQL transition tables let a bulk statement lock its usage rows before
// touching account revisions. Per-row revision locks would invert that order
// against a concurrent settlement while retention deletes multiple rows.
var postgresAccountUsageCacheTriggers = []string{
	`CREATE OR REPLACE FUNCTION pi_usage_cache_insert() RETURNS trigger LANGUAGE plpgsql AS $usage$
 BEGIN
  INSERT INTO account_usage_versions(account_id,revision)
  SELECT account_id,1 FROM new_usage WHERE outcome<>'running' AND account_id>0 GROUP BY account_id ORDER BY account_id
  ON CONFLICT(account_id) DO UPDATE SET revision=account_usage_versions.revision+1;
  INSERT INTO account_usage_changes(usage_record_id,account_id,revision)
  SELECT n.id,n.account_id,v.revision FROM new_usage n JOIN account_usage_versions v ON v.account_id=n.account_id WHERE n.outcome<>'running'
  ON CONFLICT(usage_record_id) DO UPDATE SET account_id=excluded.account_id,revision=excluded.revision;
  RETURN NULL;
 END; $usage$`,
	`CREATE OR REPLACE FUNCTION pi_usage_cache_update() RETURNS trigger LANGUAGE plpgsql AS $usage$
 BEGIN
  INSERT INTO account_usage_versions(account_id,revision,generation)
  SELECT account_id,1,max(reset_generation) FROM (
   SELECT account_id,0 AS reset_generation FROM new_usage WHERE outcome<>'running' AND account_id>0
   UNION ALL
   SELECT o.account_id,1 FROM old_usage o JOIN new_usage n ON n.id=o.id
   WHERE o.outcome<>'running' AND o.account_id>0 AND (n.account_id<>o.account_id OR n.outcome='running')
  ) affected GROUP BY account_id ORDER BY account_id
  ON CONFLICT(account_id) DO UPDATE SET revision=account_usage_versions.revision+1,generation=account_usage_versions.generation+excluded.generation;
  DELETE FROM account_usage_changes WHERE usage_record_id IN (SELECT id FROM new_usage WHERE outcome='running' OR account_id<=0);
  INSERT INTO account_usage_changes(usage_record_id,account_id,revision)
  SELECT n.id,n.account_id,v.revision FROM new_usage n JOIN account_usage_versions v ON v.account_id=n.account_id WHERE n.outcome<>'running'
  ON CONFLICT(usage_record_id) DO UPDATE SET account_id=excluded.account_id,revision=excluded.revision;
  RETURN NULL;
 END; $usage$`,
	`CREATE OR REPLACE FUNCTION pi_usage_cache_delete() RETURNS trigger LANGUAGE plpgsql AS $usage$
 BEGIN
  INSERT INTO account_usage_versions(account_id,revision,generation)
  SELECT account_id,1,1 FROM old_usage WHERE outcome<>'running' AND account_id>0 GROUP BY account_id ORDER BY account_id
  ON CONFLICT(account_id) DO UPDATE SET revision=account_usage_versions.revision+1,generation=account_usage_versions.generation+1;
  RETURN NULL;
 END; $usage$`,
	`DROP TRIGGER IF EXISTS usage_cache_insert ON usage_records`,
	`CREATE TRIGGER usage_cache_insert AFTER INSERT ON usage_records REFERENCING NEW TABLE AS new_usage FOR EACH STATEMENT EXECUTE FUNCTION pi_usage_cache_insert()`,
	`DROP TRIGGER IF EXISTS usage_cache_update ON usage_records`,
	`CREATE TRIGGER usage_cache_update AFTER UPDATE ON usage_records REFERENCING OLD TABLE AS old_usage NEW TABLE AS new_usage FOR EACH STATEMENT EXECUTE FUNCTION pi_usage_cache_update()`,
	`DROP TRIGGER IF EXISTS usage_cache_delete ON usage_records`,
	`CREATE TRIGGER usage_cache_delete AFTER DELETE ON usage_records REFERENCING OLD TABLE AS old_usage FOR EACH STATEMENT EXECUTE FUNCTION pi_usage_cache_delete()`,
	`CREATE OR REPLACE FUNCTION pi_usage_cache_reprice() RETURNS trigger LANGUAGE plpgsql AS $usage$
 BEGIN
  IF TG_OP='DELETE' THEN
   INSERT INTO account_usage_versions(account_id,revision,generation)
   SELECT u.account_id,1,1 FROM old_costs c JOIN usage_records u ON u.id=c.usage_record_id WHERE u.account_id>0 GROUP BY u.account_id ORDER BY u.account_id
   ON CONFLICT(account_id) DO UPDATE SET revision=account_usage_versions.revision+1,generation=account_usage_versions.generation+1;
  ELSE
   INSERT INTO account_usage_versions(account_id,revision,generation)
   SELECT u.account_id,1,1 FROM new_costs c JOIN usage_records u ON u.id=c.usage_record_id WHERE u.account_id>0 GROUP BY u.account_id ORDER BY u.account_id
   ON CONFLICT(account_id) DO UPDATE SET revision=account_usage_versions.revision+1,generation=account_usage_versions.generation+1;
  END IF;
  RETURN NULL;
 END; $usage$`,
	`DROP TRIGGER IF EXISTS usage_cache_reprice_insert ON usage_repriced_costs`,
	`CREATE TRIGGER usage_cache_reprice_insert AFTER INSERT ON usage_repriced_costs REFERENCING NEW TABLE AS new_costs FOR EACH STATEMENT EXECUTE FUNCTION pi_usage_cache_reprice()`,
	`DROP TRIGGER IF EXISTS usage_cache_reprice_update ON usage_repriced_costs`,
	`CREATE TRIGGER usage_cache_reprice_update AFTER UPDATE ON usage_repriced_costs REFERENCING NEW TABLE AS new_costs FOR EACH STATEMENT EXECUTE FUNCTION pi_usage_cache_reprice()`,
	`DROP TRIGGER IF EXISTS usage_cache_reprice_delete ON usage_repriced_costs`,
	`CREATE TRIGGER usage_cache_reprice_delete AFTER DELETE ON usage_repriced_costs REFERENCING OLD TABLE AS old_costs FOR EACH STATEMENT EXECUTE FUNCTION pi_usage_cache_reprice()`,
	`CREATE OR REPLACE FUNCTION pi_usage_cache_settings() RETURNS trigger LANGUAGE plpgsql AS $usage$
 BEGIN
  IF TG_OP='DELETE' THEN
   IF OLD.key='settings.pricing_overrides_json' THEN
    UPDATE usage_cache_metadata SET settings_revision=settings_revision+1 WHERE singleton=1;
   END IF;
  ELSIF NEW.key='settings.pricing_overrides_json' THEN
   IF TG_OP='INSERT' OR NEW.value IS DISTINCT FROM OLD.value THEN
    UPDATE usage_cache_metadata SET settings_revision=settings_revision+1 WHERE singleton=1;
   END IF;
  END IF;
  RETURN NULL;
 END; $usage$`,
	`DROP TRIGGER IF EXISTS usage_cache_settings ON settings`,
	`CREATE TRIGGER usage_cache_settings AFTER INSERT OR UPDATE OR DELETE ON settings FOR EACH ROW EXECUTE FUNCTION pi_usage_cache_settings()`,
}
