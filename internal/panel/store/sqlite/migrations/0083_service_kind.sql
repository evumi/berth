-- The protocol a service serves (core.ServiceKind): http, grpc or background. Every existing
-- service was an HTTP service, so the default keeps it one.
ALTER TABLE services ADD COLUMN kind TEXT NOT NULL DEFAULT 'http';
-- What an instance was created as: routing and health checks follow the running container,
-- not a later edit of its service. healthcheck: Berth set the container's Docker HEALTHCHECK.
ALTER TABLE instances ADD COLUMN kind TEXT NOT NULL DEFAULT 'http';
ALTER TABLE instances ADD COLUMN healthcheck INTEGER NOT NULL DEFAULT 0;
-- The grpc.health.v1 service name a grpc instance is probed with, fixed like its kind.
ALTER TABLE instances ADD COLUMN grpc_service TEXT NOT NULL DEFAULT '';
