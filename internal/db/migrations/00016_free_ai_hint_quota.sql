-- +goose Up
UPDATE plans
SET daily_ai_hint_limit = CASE code
        WHEN 'free' THEN 1
        WHEN 'pro' THEN 20
    END,
    updated_at = now()
WHERE code IN ('free', 'pro');

-- +goose Down
-- Обратные миграции запрещены.
