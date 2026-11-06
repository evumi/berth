-- DuckDB writer protocols are generic: duckdb.handoff becomes duckdb.writer, and the Evumi
-- protocol names become the generic ones the image label declares.
UPDATE services
   SET duckdb = json_remove(json_set(duckdb, '$.writer',
                CASE json_extract(duckdb, '$.handoff')
                    WHEN 'evumi-v1' THEN 'handoff-v1'
                    WHEN 'evumi-lease-v1' THEN 'lease-v1'
                    ELSE json_extract(duckdb, '$.handoff') END), '$.handoff')
 WHERE json_valid(duckdb) AND json_type(duckdb, '$.handoff') = 'text' AND json_extract(duckdb, '$.handoff') <> '';

UPDATE services
   SET duckdb = json_remove(duckdb, '$.handoff')
 WHERE json_valid(duckdb) AND json_type(duckdb, '$.handoff') IS NOT NULL;

-- Per-instance addresses were implied by the Evumi releases that read them (0.2.22, 0.2.23);
-- now a service asks for them. Exactly the services that had them keep them: lease services and
-- the volume-less Evumi app on those digests.
ALTER TABLE services ADD COLUMN instance_addressing INTEGER NOT NULL DEFAULT 0;
UPDATE services SET instance_addressing = 1
 WHERE json_valid(source) AND json_extract(source, '$.image') IN (
         'ghcr.io/evumi/evumi@sha256:a07686d70576e582cf26980eaaa3658670cf5605804f0629fba5df40ad32184d',
         'ghcr.io/evumi/evumi@sha256:467cd72c33d4671b55dc1744fcc44138573af4448b617ba466307b3f43909eb4',
         'ghcr.io/evumi/evumi@sha256:910a85413905068a055bcf72780c7d9716fd53dd5b8a2455aa25d869347ba9d2',
         'ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af')
   AND ((json_valid(duckdb) AND json_extract(duckdb, '$.writer') = 'lease-v1')
        OR (integration = 'evumi' AND volumes IN ('', 'null', '[]') AND volume_overlap = 0));

-- The writer protocol the deployment's image implements: verified by the agent from now on.
-- Deployments of the digests reviewed before the label (duckdb/legacy.go) had it checked by
-- the panel, so their next deployment still hands over instead of stopping them first.
ALTER TABLE deployments ADD COLUMN writer TEXT NOT NULL DEFAULT '';
UPDATE deployments SET writer = 'handoff-v1'
 WHERE image IN (
         'ghcr.io/evumi/evumi@sha256:ba23a68a5283a8bb5d32221b5c0e4f9afbc8b5d1e2d88a1688983c2e4ae00f60',
         'ghcr.io/evumi/evumi@sha256:ed1f826a8de8420d9878668fbfcf9d606596cf1f0edbabe1f6e6538ccd901a6b',
         'ghcr.io/evumi/evumi@sha256:58b2cd3ac2031421fe653bc5ba35cac9e104121d01e1bc42180697bc63ce999b',
         'ghcr.io/evumi/evumi@sha256:aaac8daeee00151e5583b68b6a2ea53896299264855be61613137cc642df2ee2',
         'ghcr.io/evumi/evumi@sha256:a07686d70576e582cf26980eaaa3658670cf5605804f0629fba5df40ad32184d',
         'ghcr.io/evumi/evumi@sha256:467cd72c33d4671b55dc1744fcc44138573af4448b617ba466307b3f43909eb4',
         'ghcr.io/evumi/evumi@sha256:910a85413905068a055bcf72780c7d9716fd53dd5b8a2455aa25d869347ba9d2',
         'ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af')
   AND service_id IN (SELECT id FROM services WHERE json_valid(duckdb) AND json_extract(duckdb, '$.writer') = 'handoff-v1');
UPDATE deployments SET writer = 'lease-v1'
 WHERE image IN (
         'ghcr.io/evumi/evumi@sha256:467cd72c33d4671b55dc1744fcc44138573af4448b617ba466307b3f43909eb4',
         'ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af')
   AND service_id IN (SELECT id FROM services WHERE json_valid(duckdb) AND json_extract(duckdb, '$.writer') = 'lease-v1');
