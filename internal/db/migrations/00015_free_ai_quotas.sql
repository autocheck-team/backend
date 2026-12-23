-- +goose Up
UPDATE plans
SET daily_test_generation_limit = 1, daily_ai_hint_limit = 1, updated_at = now()
WHERE code = 'free';

-- +goose Down
-- Обратные миграции запрещены.
