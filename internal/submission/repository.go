// Package submission — посылки: приём решений, постановка в очередь проверки и результаты.
package submission

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/autocheck-team/backend/internal/billing"
)

// ErrNotFound — посылки или задания нет.
var ErrNotFound = errors.New("not found")

// errDuplicateRequest — посылка с таким client_request_id уже есть (гонка двух повторов).
var errDuplicateRequest = errors.New("duplicate client request")

// Submission — посылка.
type Submission struct {
	ID              uuid.UUID
	ProblemID       uuid.UUID
	ProblemAuthorID uuid.UUID
	UserID          uuid.UUID
	LanguageID      string
	SourceKey       string
	SourceSize      int32
	ClientRequestID *uuid.UUID
	QueuePosition   *int32
	Status          string  // значения submission_status
	Verdict         *string // значения verdict: OK, CE, WA, TL, ML, RE, SE
	Score           *int32
	MaxTimeMS       *int32
	MaxMemoryKB     *int32
	CompileLog      *string
	CreatedAt       time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
}

// TestRun — результат на одном тесте.
type TestRun struct {
	InputKey    string
	ExpectedKey string
	StdoutKey   *string
	CPUTimeMS   int32
	StderrTail  string
	TestCaseID  uuid.UUID
	Ordinal     int32
	IsSample    bool
	Verdict     string
	TimeMS      int32
	MemoryKB    int32
}

// Target — то, что нужно знать о задании и языке для приёма посылки.
type Target struct {
	IsPublished     bool
	AuthorID        uuid.UUID
	LanguageAllowed bool
	// SourceFile — имя файла с исходником в песочнице, например "main.go".
	SourceFile string
}

// ListFilter — какие посылки вернуть.
type ListFilter struct {
	UserID    uuid.UUID // uuid.Nil — любого пользователя
	ProblemID uuid.UUID // uuid.Nil — любого задания
	After     uuid.UUID
	Limit     int
}

// Repository — посылки в PostgreSQL.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository создаёт Repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// Target возвращает сведения о задании и языке. ErrNotFound — задания нет.
func (r *Repository) Target(ctx context.Context, problemID uuid.UUID, languageID string) (Target, error) {
	var (
		t          Target
		sourceFile *string
	)
	err := r.pool.QueryRow(ctx, `
		SELECT p.is_published, p.author_id, l.source_file,
		       l.id IS NOT NULL AND EXISTS (
		           SELECT 1 FROM problem_languages pl WHERE pl.problem_id = p.id AND pl.language_id = l.id)
		FROM problems p
		LEFT JOIN languages l ON l.id = $2 AND l.is_active
		WHERE p.id = $1`, problemID, languageID).Scan(&t.IsPublished, &t.AuthorID, &sourceFile, &t.LanguageAllowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Target{}, ErrNotFound
	}
	if err != nil {
		return Target{}, fmt.Errorf("get submission target %s: %w", problemID, err)
	}
	if sourceFile != nil {
		t.SourceFile = *sourceFile
	}
	return t, nil
}

const submissionColumns = `
	s.id, s.problem_id, p.author_id, s.user_id, s.language_id, s.source_key, s.source_size,
	s.client_request_id, s.status::text, s.verdict::text, s.score, s.max_time_ms, s.max_memory_kb,
	s.compile_log, s.created_at, s.started_at, s.finished_at,
 CASE WHEN s.status NOT IN ('done','failed') THEN (
    SELECT (1 + (SELECT count(*) FROM judge_jobs q JOIN submissions active ON active.id=q.submission_id
        WHERE active.status NOT IN ('done','failed')
        AND (q.locked_by IS NULL OR q.locked_until < now())
        AND (q.run_after,q.id) < (j.run_after,j.id)))::int
    FROM judge_jobs j WHERE j.submission_id=s.id AND (j.locked_by IS NULL OR j.locked_until < now())
 ) END`

const submissionFrom = ` FROM submissions s JOIN problems p ON p.id = s.problem_id`

func scanSubmission(row pgx.Row) (Submission, error) {
	var s Submission
	err := row.Scan(&s.ID, &s.ProblemID, &s.ProblemAuthorID, &s.UserID, &s.LanguageID, &s.SourceKey, &s.SourceSize,
		&s.ClientRequestID, &s.Status, &s.Verdict, &s.Score, &s.MaxTimeMS, &s.MaxMemoryKB,
		&s.CompileLog, &s.CreatedAt, &s.StartedAt, &s.FinishedAt, &s.QueuePosition)
	if errors.Is(err, pgx.ErrNoRows) {
		return Submission{}, ErrNotFound
	}
	return s, err
}

const (
	userCapacity  = 8
	queueCapacity = 200
)

var (
	errUserCapacity  = errors.New("у вас уже 8 посылок в очереди или на проверке, дождитесь результата")
	errQueueCapacity = errors.New("очередь проверок заполнена, повторите отправку позже")
)

type capacityReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// CheckCapacity позволяет отклонить запрос до загрузки исходника в S3.
func (r *Repository) CheckCapacity(ctx context.Context, user uuid.UUID) error {
	return checkCapacity(ctx, r.pool, user)
}

func checkCapacity(ctx context.Context, db capacityReader, user uuid.UUID) error {
	var total, personal int
	err := db.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE s.user_id=$1)
    FROM judge_jobs j JOIN submissions s ON s.id=j.submission_id
    WHERE s.status NOT IN ('done','failed')`, user).Scan(&total, &personal)
	if err != nil {
		return fmt.Errorf("count active submissions: %w", err)
	}
	if personal >= userCapacity {
		return errUserCapacity
	}
	if total >= queueCapacity {
		return errQueueCapacity
	}
	return nil
}

// Create сохраняет посылку и ставит её в очередь проверки одной транзакцией:
// посылка не может оказаться в базе без задания в очереди.
func (r *Repository) Create(ctx context.Context, s Submission) (Submission, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE id=$1 FOR UPDATE`, s.UserID); err != nil {
			return fmt.Errorf("lock submission owner: %w", err)
		}
		// Повтор с прежним ключом не расходует квоту, даже при гонке двух запросов.
		if s.ClientRequestID != nil {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM submissions WHERE user_id=$1 AND client_request_id=$2)`, s.UserID, *s.ClientRequestID).Scan(&exists); err != nil {
				return fmt.Errorf("check submission retry: %w", err)
			}
			if exists {
				return errDuplicateRequest
			}
		}
		budget, err := billing.CheckSubmission(ctx, tx, s.UserID, s.ProblemID, s.LanguageID)
		if err != nil {
			return err
		}
		// Разные пользователи могут одновременно претендовать на последнее место.
		// Блокировка до commit сериализует только приём, без S3 и выполнения тестов.
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1094927688,1)`); err != nil {
			return fmt.Errorf("lock queue admission: %w", err)
		}
		if err = checkCapacity(ctx, tx, s.UserID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO submissions (id, problem_id, user_id, language_id, source_key, source_size, client_request_id, test_run_budget)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			s.ID, s.ProblemID, s.UserID, s.LanguageID, s.SourceKey, s.SourceSize, s.ClientRequestID, budget)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO judge_jobs (submission_id) VALUES ($1)`, s.ID)
		return err
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UniqueViolation &&
			pgErr.ConstraintName == "submissions_client_request_key" {
			return Submission{}, errDuplicateRequest
		}
		return Submission{}, fmt.Errorf("create submission: %w", err)
	}
	return r.Get(ctx, s.ID)
}

// FindByClientRequest ищет посылку пользователя по ключу идемпотентности.
func (r *Repository) FindByClientRequest(ctx context.Context, userID, requestID uuid.UUID) (Submission, error) {
	s, err := scanSubmission(r.pool.QueryRow(ctx, `SELECT `+submissionColumns+submissionFrom+`
		WHERE s.user_id = $1 AND s.client_request_id = $2`, userID, requestID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Submission{}, fmt.Errorf("find submission by client request: %w", err)
	}
	return s, err
}

// Get возвращает посылку.
func (r *Repository) Get(ctx context.Context, id uuid.UUID) (Submission, error) {
	s, err := scanSubmission(r.pool.QueryRow(ctx, `SELECT `+submissionColumns+submissionFrom+` WHERE s.id = $1`, id))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Submission{}, fmt.Errorf("get submission %s: %w", id, err)
	}
	return s, err
}

// List возвращает страницу посылок, новые первыми.
func (r *Repository) List(ctx context.Context, f ListFilter) ([]Submission, error) {
	var (
		conds []string
		args  []any
	)
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if f.UserID != uuid.Nil {
		conds = append(conds, "s.user_id = "+arg(f.UserID))
	}
	if f.ProblemID != uuid.Nil {
		conds = append(conds, "s.problem_id = "+arg(f.ProblemID))
	}
	if f.After != uuid.Nil {
		conds = append(conds, "s.id < "+arg(f.After))
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	rows, err := r.pool.Query(ctx,
		`SELECT `+submissionColumns+submissionFrom+where+` ORDER BY s.id DESC LIMIT `+arg(f.Limit), args...)
	if err != nil {
		return nil, fmt.Errorf("list submissions: %w", err)
	}
	subs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Submission, error) { return scanSubmission(row) })
	if err != nil {
		return nil, fmt.Errorf("list submissions: %w", err)
	}
	return subs, nil
}

// TestRuns возвращает результаты посылки по тестам в порядке тестов.
func (r *Repository) TestRuns(ctx context.Context, submissionID uuid.UUID) ([]TestRun, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := r.pool.Query(ctx, `
		SELECT tr.test_case_id, tc.ordinal, tc.is_sample, tr.verdict::text, tr.time_ms, tr.memory_kb, tr.cpu_time_ms,
		       CASE WHEN tc.is_sample THEN coalesce(tr.stderr_tail, '') ELSE '' END,
		       CASE WHEN tc.is_sample THEN tc.input_key ELSE '' END,
		       CASE WHEN tc.is_sample THEN tc.expected_key ELSE '' END,
		       CASE WHEN tc.is_sample THEN tr.stdout_key ELSE NULL END
		FROM test_runs tr JOIN test_cases tc ON tc.id = tr.test_case_id
		WHERE tr.submission_id = $1
		ORDER BY tc.ordinal`, submissionID)
	if err != nil {
		return nil, fmt.Errorf("list test runs: %w", err)
	}
	runs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (TestRun, error) {
		var t TestRun
		err := row.Scan(&t.TestCaseID, &t.Ordinal, &t.IsSample, &t.Verdict, &t.TimeMS, &t.MemoryKB,
			&t.CPUTimeMS, &t.StderrTail, &t.InputKey, &t.ExpectedKey, &t.StdoutKey)
		return t, err
	})
	if err != nil {
		return nil, fmt.Errorf("list test runs: %w", err)
	}
	return runs, nil
}
