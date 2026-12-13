CREATE TABLE external_operations (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    business_id UUID NOT NULL REFERENCES businesses(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('sync_business', 'sync_schedule', 'sync_special_dates')),
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processing', 'done', 'failed', 'canceled')),
    attempts INT NOT NULL DEFAULT 0,
    max_attempts INT NOT NULL DEFAULT 5,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    claimed_at TIMESTAMPTZ,
    claim_owner TEXT,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX idx_external_operations_pending_coalesce
    ON external_operations (business_id, kind) WHERE status = 'pending';
CREATE INDEX idx_external_operations_due
    ON external_operations (next_attempt_at, created_at) WHERE status = 'pending';
CREATE INDEX idx_external_operations_processing
    ON external_operations (business_id, claimed_at) WHERE status = 'processing';
-- SKIP LOCKED can select two different kinds for the same business in concurrent snapshots.
CREATE UNIQUE INDEX idx_external_operations_one_active
    ON external_operations (business_id) WHERE status = 'processing';
