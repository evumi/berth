-- Node warnings (relayed mesh, isolation not enforced, no gVisor), a JSON array of strings.
ALTER TABLE nodes ADD COLUMN warnings TEXT NOT NULL DEFAULT '[]';
