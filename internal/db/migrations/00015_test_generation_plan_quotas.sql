-- +goose Up
UPDATE plans
SET daily_test_generation_limit = CASE code
        WHEN 'free' THEN 10
        WHEN 'pro' THEN 50
    END,
    updated_at = now()
WHERE code IN ('free', 'pro');

-- +goose Down
-- Обратные миграции запрещены.
