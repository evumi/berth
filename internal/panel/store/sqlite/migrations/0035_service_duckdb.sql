-- JSON core.DuckDB; 'null' for services without an embedded DuckDB database.
ALTER TABLE services ADD COLUMN duckdb TEXT NOT NULL DEFAULT 'null';
