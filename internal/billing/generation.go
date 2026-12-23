package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// GenerationLimitError сообщает время до начала следующих суток UTC.
type GenerationLimitError struct{ RetryAfter time.Duration }

// Error возвращает безопасную причину отказа.
func (e *GenerationLimitError) Error() string { return "daily test generation limit exhausted" }

// CheckTestGeneration проверяет дневную квоту тарифа под блокировкой строки пользователя.
// Очередь и выполнение резервируют квоту. При переходе в failed (4) резерв освобождается.
func CheckTestGeneration(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	limits, err := Snapshot(ctx, tx, userID)
	if err != nil {
		return fmt.Errorf("read generation entitlement: %w", err)
	}
	var used int
	var retrySeconds float64
	err = tx.QueryRow(ctx, `WITH bounds AS (SELECT date_trunc('day',now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS day_start)
 SELECT (SELECT count(*) FROM test_generations WHERE user_id=$1 AND created_at>=b.day_start AND status<>4),
 extract(epoch FROM (b.day_start+interval '24 hours'-now()))::double precision
 FROM bounds b`, userID).Scan(&used, &retrySeconds)
	if err != nil {
		return fmt.Errorf("read daily generation quota: %w", err)
	}
	if used >= int(limits.Plan.DailyTestGenerationLimit) {
		return &GenerationLimitError{RetryAfter: time.Duration(retrySeconds * float64(time.Second))}
	}
	return nil
}
