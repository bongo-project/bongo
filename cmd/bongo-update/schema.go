package main

// The tables hold a UTC calendar day, a version, counts and the random
// instance ID. Nothing else about the client is stored. Every statement is
// idempotent, so startup can run them all against an existing database.
const (
	// createSeen is the day's set of instance IDs, kept until the day is
	// rolled up.
	createSeen = `CREATE TABLE IF NOT EXISTS seen (
  day DATE NOT NULL,
  version TEXT NOT NULL,
  instance_id TEXT NOT NULL,
  PRIMARY KEY (day, version, instance_id)
)`

	// createDailyCounts is the aggregate: distinct instances per version per
	// UTC day.
	createDailyCounts = `CREATE TABLE IF NOT EXISTS daily_counts (
  day DATE NOT NULL,
  version TEXT NOT NULL,
  instances BIGINT NOT NULL,
  PRIMARY KEY (day, version)
)`

	// addNewInstances adds the count of instances first seen on the day. Rows
	// written before the column existed read 0.
	addNewInstances = `ALTER TABLE daily_counts ADD COLUMN IF NOT EXISTS new_instances BIGINT NOT NULL DEFAULT 0`

	// createInstances holds, per instance, the first and last day it was seen
	// and the version of its latest check. A row is deleted 30 days after the
	// instance last checked in, so an instance that returns after that counts
	// as new again.
	createInstances = `CREATE TABLE IF NOT EXISTS instances (
  instance_id TEXT PRIMARY KEY,
  first_day DATE NOT NULL,
  last_day DATE NOT NULL,
  version TEXT NOT NULL
)`

	// testIDPattern matches the all-zero instance ID used to try the endpoint
	// by hand. It is kept in the day's seen set like any other ID but never
	// counted and never written to instances.
	testIDPattern = `^0+$`

	insertSeen = `INSERT INTO seen (day, version, instance_id) VALUES ($1::date, $2, $3) ON CONFLICT DO NOTHING`

	// upsertInstance moves last_day forward and takes the version of the
	// latest day; within a day the last check wins. A check stamped with an
	// earlier day (a request that crossed midnight) can only move first_day
	// back.
	upsertInstance = `INSERT INTO instances (instance_id, first_day, last_day, version)
SELECT $3, $1::date, $1::date, $2 WHERE $3 !~ '` + testIDPattern + `'
ON CONFLICT (instance_id) DO UPDATE SET
  first_day = LEAST(instances.first_day, EXCLUDED.first_day),
  version = CASE WHEN EXCLUDED.last_day >= instances.last_day THEN EXCLUDED.version ELSE instances.version END,
  last_day = GREATEST(instances.last_day, EXCLUDED.last_day)`

	// rollupSQL moves every day before $1 into daily_counts. DELETE ...
	// RETURNING locks the rows, so two overlapping runs count each row once.
	// The upsert is additive: a late row for a day already rolled up adds to
	// that day's counts. An instance is new on a day when its first_day is
	// that day. The test ID's rows are deleted and not counted.
	rollupSQL = `WITH gone AS (DELETE FROM seen WHERE day < $1::date RETURNING day, version, instance_id)
INSERT INTO daily_counts (day, version, instances, new_instances)
SELECT g.day, g.version, count(*), count(*) FILTER (WHERE i.first_day = g.day)
FROM gone g LEFT JOIN instances i ON i.instance_id = g.instance_id
WHERE g.instance_id !~ '` + testIDPattern + `'
GROUP BY g.day, g.version
ON CONFLICT (day, version) DO UPDATE SET
  instances = daily_counts.instances + EXCLUDED.instances,
  new_instances = daily_counts.new_instances + EXCLUDED.new_instances`

	retentionSQL = `DELETE FROM daily_counts WHERE day < $1::date`

	// expireInstancesSQL deletes instances last seen before $1, the day 30
	// days before today. It runs after rollupSQL, so the new-instance join of
	// a day being rolled up still finds its rows.
	expireInstancesSQL = `DELETE FROM instances WHERE last_day < $1::date OR instance_id ~ '` + testIDPattern + `'`

	// selectDay is the rolled-up counts of one day, by version. COLLATE "C"
	// keeps the order independent of the database's locale.
	selectDay = `SELECT version, instances, new_instances FROM daily_counts WHERE day = $1::date ORDER BY version COLLATE "C"`

	// selectActive is the distinct instances last seen on or after $1, by the
	// version of their latest check.
	selectActive = `SELECT version, count(*) FROM instances
WHERE last_day >= $1::date AND instance_id !~ '` + testIDPattern + `'
GROUP BY version ORDER BY version COLLATE "C"`
)
