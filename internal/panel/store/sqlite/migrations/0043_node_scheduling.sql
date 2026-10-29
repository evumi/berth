-- Node roles beyond ingress/worker and cordon (admin-owned), the agent's architecture, and the
-- architecture a deployment's image was built for (arch-aware placement on mixed clusters).
ALTER TABLE nodes ADD COLUMN arch TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN builder INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN cordoned INTEGER NOT NULL DEFAULT 0;
ALTER TABLE deployments ADD COLUMN image_arch TEXT NOT NULL DEFAULT '';
