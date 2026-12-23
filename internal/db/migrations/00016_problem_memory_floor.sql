-- +goose Up
-- Docker не создаёт контейнеры с лимитом меньше 6 МиБ.
UPDATE problems SET memory_limit_kb = 6144, updated_at = now()
WHERE memory_limit_kb < 6144;

ALTER TABLE problems ADD CONSTRAINT problems_check_docker_memory_min
    CHECK (memory_limit_kb >= 6144);

-- У ожидающих генераций собственный снимок лимита. Историю не меняем.
UPDATE test_generations
SET task = jsonb_set(task, '{MemoryLimitKB}', '6144'), updated_at = now()
WHERE status IN (1, 2) AND (task->>'MemoryLimitKB')::integer < 6144;

-- +goose Down
-- Обратные миграции запрещены.
