-- The service checks legacy @handles as well. Serialize concurrent claims
-- of the same canonical Telegram chat across different businesses here.
CREATE UNIQUE INDEX uq_active_telegram_channel ON integrations (external_id)
    WHERE platform = 'telegram' AND status = 'active' AND deleted_at IS NULL
      AND external_id ~ '^-?[0-9]+$';
