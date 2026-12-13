UPDATE email_outbox SET status = 'pending' WHERE status = 'processing';
DROP INDEX IF EXISTS idx_email_outbox_processing;
ALTER TABLE email_outbox DROP COLUMN claimed_at;
