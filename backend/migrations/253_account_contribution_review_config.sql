ALTER TABLE account_submissions ADD COLUMN IF NOT EXISTS review_config JSONB;

UPDATE account_submissions AS submission
SET review_config = jsonb_build_object(
    'target_group_ids', task.target_group_ids,
    'reward_group_id', task.reward_group_id,
    'reward_days', task.reward_days
)
FROM account_tasks AS task
WHERE submission.task_id = task.id AND submission.review_config IS NULL;

UPDATE account_submissions
SET verification_status = 'authorized'
WHERE verification_status = 'passed' AND model_count = 0;

WITH frozen_accounts AS (
    UPDATE accounts AS account
    SET status = 'inactive', schedulable = FALSE, updated_at = NOW()
    FROM account_submissions AS submission
    WHERE submission.account_id = account.id AND submission.status = 'pending'
      AND account.deleted_at IS NULL AND (account.status <> 'inactive' OR account.schedulable)
    RETURNING account.id
)
INSERT INTO scheduler_outbox (event_type, account_id)
SELECT 'account_changed', id FROM frozen_accounts;
