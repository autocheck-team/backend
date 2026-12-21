package submission

import (
	"sync"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	"github.com/autocheck-team/backend/internal/auth"
	v1 "github.com/autocheck-team/backend/pkg/api/autocheck/v1"
)

func TestQueueCapacityAndPosition(t *testing.T) {
	f := setup(t)
	key := uuid.NewString()
	first := f.submit(t, f.student, f.published, "python3.14", "print(1)", key)
	second := f.submit(t, f.student2, f.published, "python3.14", "print(2)", "")
	if first.GetQueuePosition() != 1 || second.GetQueuePosition() != 2 {
		t.Fatal("unexpected initial positions")
	}
	var wg sync.WaitGroup
	results := make(chan error, 2*userCapacity)
	for range cap(results) {
		wg.Go(func() {
			_, err := f.svc.CreateSubmission(as(f.student), &v1.CreateSubmissionRequest{ProblemId: f.published.String(), LanguageId: "python3.14", Source: "print(3)"})
			results <- err
		})
	}
	wg.Wait()
	close(results)
	accepted := 1
	for err := range results {
		if err == nil {
			accepted++
		} else {
			wantCode(t, err, codes.ResourceExhausted)
		}
	}
	if accepted != userCapacity {
		t.Fatalf("accepted %d", accepted)
	}
	if f.submit(t, f.student, f.published, "python3.14", "print(1)", key).GetId() != first.GetId() {
		t.Fatal("duplicate admitted")
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE judge_jobs SET locked_by='test',locked_until=now()+interval '60 seconds' WHERE submission_id=$1`, first.GetId()); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{first.GetId(), second.GetId()} {
		sub, err := f.svc.repo.Get(t.Context(), uuid.MustParse(id))
		if err != nil || (i == 0 && sub.QueuePosition != nil) || (i == 1 && (sub.QueuePosition == nil || *sub.QueuePosition != 1)) {
			t.Fatalf("position %d: %v %v", i, sub.QueuePosition, err)
		}
	}
}

func TestLastQueueSlot(t *testing.T) {
	f := setup(t)
	_, err := f.pool.Exec(t.Context(), `WITH inserted AS (INSERT INTO submissions(problem_id,user_id,language_id,source_key,source_size)
 SELECT $1,$2,'python3.14','source',1 FROM generate_series(1,$3::int) RETURNING id)
 INSERT INTO judge_jobs(submission_id) SELECT id FROM inserted`, f.published, f.author.ID, queueCapacity-1)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, who := range []auth.Principal{f.student, f.student2} {
		wg.Go(func() {
			_, err := f.svc.CreateSubmission(as(who), &v1.CreateSubmissionRequest{ProblemId: f.published.String(), LanguageId: "python3.14", Source: "print(3)"})
			results <- err
		})
	}
	wg.Wait()
	a, b := <-results, <-results
	if a == nil {
		a, b = b, a
	}
	if b != nil {
		t.Fatal(b)
	}
	wantCode(t, a, codes.ResourceExhausted)
}
