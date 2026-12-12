ALTER TABLE email_outbox ADD COLUMN claimed_at TIMESTAMPTZ;
CREATE INDEX idx_email_outbox_processing ON email_outbox (claimed_at) WHERE status = 'processing';
