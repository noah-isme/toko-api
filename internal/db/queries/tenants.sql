-- Tenants the worker's reservation sweep visits. Only active tenants are swept.
-- name: ListActiveTenantIDs :many
SELECT id FROM tenants WHERE status = 'active' ORDER BY id;
