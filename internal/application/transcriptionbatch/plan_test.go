package transcriptionbatch

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// submissionQueue plays Ruby: a submission is leased only once its plan is
// stored, each planned request as one group.
type submissionQueue struct {
	fakeQueue
	mu          sync.Mutex
	submissions []Submission
	plans       []SubmissionPlan
	planned     [][]Job
	saveErr     error
	limits      []int
}

func (q *submissionQueue) ClaimSubmission(context.Context) (*Submission, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.submissions) == 0 {
		return nil, nil
	}
	return &q.submissions[0], nil
}

func (q *submissionQueue) SaveSubmissionPlan(_ context.Context, id int64, plan SubmissionPlan) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.saveErr != nil {
		err := q.saveErr
		q.saveErr = nil
		return err
	}
	q.plans = append(q.plans, plan)
	for i, group := range plan.Groups {
		var jobs []Job
		for _, planned := range group {
			job := batchOf(planned.JobID, q.submissions[0].OrganizationID, 10)
			job.SubmissionID, job.DispatchGroup = id, int64(i+1)
			jobs = append(jobs, job)
		}
		q.planned = append(q.planned, jobs)
	}
	q.submissions = q.submissions[1:]
	return nil
}

func (q *submissionQueue) LeaseRequests(_ context.Context, limit int) ([]Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.limits = append(q.limits, limit)
	var jobs []Job
	for ; limit > 0 && len(q.planned) > 0; limit-- {
		jobs = append(jobs, q.planned[0]...)
		q.planned = q.planned[1:]
	}
	return jobs, nil
}

func submissionOf(id, organization int64, lengths ...int64) Submission {
	submission := Submission{ID: id, OrganizationID: organization, RequestMaxAudioMS: 3_599_000, RequestMaxRecordings: 20}
	for i, length := range lengths {
		submission.Recordings = append(submission.Recordings, SubmissionRecording{JobID: id*100 + int64(i), AudioSpeed: 1,
			Batches: []SubmissionBatch{{ID: id*1000 + int64(i), RecognitionBatch: audio.PlanRecognitionBatches([][2]int64{{0, length}}, maximumPlanMS, 0)[0]}}})
	}
	return submission
}

func groupedJobs(plan SubmissionPlan) [][]int64 {
	out := make([][]int64, len(plan.Groups))
	for i, group := range plan.Groups {
		for _, batch := range group {
			out[i] = append(out[i], batch.JobID)
		}
	}
	return out
}

func TestPlanPutsAWholeSubmissionInAsFewRequestsAsFit(t *testing.T) {
	plan := Worker{}.plan(t.Context(), submissionOf(1, 1, 1_800_000, 1_200_000, 1_700_000, 2_300_000))
	if want := [][]int64{{100, 102}, {101, 103}}; !reflect.DeepEqual(groupedJobs(plan), want) {
		t.Fatalf("groups %v, want %v", groupedJobs(plan), want)
	}
	if want := []int64{1000, 1001, 1002, 1003}; !reflect.DeepEqual(plan.BatchIDs, want) {
		t.Fatalf("batch ids %v, want %v", plan.BatchIDs, want)
	}
}

func TestPlanUsesThePolicyLimitsAndNeverMixesSpeeds(t *testing.T) {
	submission := submissionOf(1, 1, 1000, 1000, 1000, 1000)
	submission.RequestMaxRecordings = 2
	submission.Recordings[1].AudioSpeed = 1.5
	if got, want := groupedJobs(Worker{}.plan(t.Context(), submission)), [][]int64{{100, 102}, {103}, {101}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("groups %v, want %v", got, want)
	}
}

// Recordings started before and after the setting changed can share a request:
// each keeps the pauses it was started with.
func TestPlanKeepsThePauseLimitOfEachRecording(t *testing.T) {
	submission := submissionOf(1, 1, 5000, 5000, 5000)
	for i, limit := range []audio.PauseLimit{0, 600, 1000} {
		submission.Recordings[i].MaximumPauseMS = limit
		submission.Recordings[i].Batches[0].RecognitionBatch = audio.PlanRecognitionBatches([][2]int64{{0, 1000}, {4000, 5000}}, maximumPlanMS, limit)[0]
	}
	plan := Worker{}.plan(t.Context(), submission)
	if len(plan.Groups) != 1 || len(plan.Groups[0]) != 3 {
		t.Fatalf("plan %+v", plan)
	}
	for i, want := range []int64{2250, 2600, 3000} {
		if got := plan.Groups[0][i]; got.DurationMS != want {
			t.Errorf("recording %d: %+v, want %d ms", got.JobID, got, want)
		}
	}
}

// A request the quota can never admit would be refused and sent one by one.
func TestPlanStaysWithinWhatTheProviderQuotaCanEverAdmit(t *testing.T) {
	tooLarge := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Code: "gateway_batch_above_quota", GatewayStatus: 422}, MaximumAudioMS: 100_000}
	w := Worker{Gateway: &checkedProvider{refusal: tooLarge}}
	if got, want := groupedJobs(w.plan(t.Context(), submissionOf(1, 1, 60_000, 60_000, 30_000))), [][]int64{{100, 102}, {101}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("groups %v, want %v", got, want)
	}
	// Used up for now: the plan is for when it recovers.
	waiting := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Code: "quota_rpm", GatewayStatus: 429}, RetryAt: time.Now().Add(time.Minute)}
	w = Worker{Gateway: &checkedProvider{refusal: waiting}}
	if got := groupedJobs(w.plan(t.Context(), submissionOf(1, 1, 60_000, 60_000, 30_000))); len(got) != 1 {
		t.Fatalf("a quota wait must not split the plan: %v", got)
	}
}

func TestSchedulerSendsPlannedRequestsAtOnceAndWhole(t *testing.T) {
	queue := &submissionQueue{submissions: []Submission{submissionOf(1, 1, 1000, 1000, 1000)}}
	// MaxBatches and Window are for batches grouped by time only.
	s := Scheduler{Worker: Worker{Queue: queue}, Workers: 1, Window: time.Hour, MaxBatches: 2, Idle: 5 * time.Millisecond}
	r := runSubmissions(t, s, 1)
	if want := [][]int64{{100, 101, 102}}; !reflect.DeepEqual(r.dispatches, want) {
		t.Fatalf("dispatches %v, want %v", r.dispatches, want)
	}
}

func TestSchedulerPlansAgainWhenThePlanCouldNotBeSaved(t *testing.T) {
	queue := &submissionQueue{submissions: []Submission{submissionOf(1, 1, 1000, 1000)}, saveErr: errors.New("changed")}
	s := Scheduler{Worker: Worker{Queue: queue}, Workers: 1, Window: 0, MaxBatches: 20, Idle: 5 * time.Millisecond}
	if r := runSubmissions(t, s, 1); len(r.dispatches[0]) != 2 {
		t.Fatalf("dispatches %v", r.dispatches)
	}
}

func TestSchedulerLetsOtherOrganizationsTakeTurnsWithALargeSubmission(t *testing.T) {
	queue := &submissionQueue{submissions: []Submission{submissionOf(1, 1, 3_000_000, 3_000_000, 3_000_000)}}
	queue.groups = [][]Job{{batchOf(7, 2, 20)}}
	s := Scheduler{Worker: Worker{Queue: queue}, Workers: 1, Window: 0, MaxBatches: 20, Idle: 5 * time.Millisecond}
	r := runSubmissions(t, s, 4)
	if at := indexOf(r.dispatches, 7); at < 0 || at > 1 {
		t.Fatalf("organization 2 waited for the whole submission: %v", r.dispatches)
	}
	for _, limit := range queue.limits {
		if limit > 1 {
			t.Fatalf("leased more planned requests than idle workers: %v", queue.limits)
		}
	}
}

func indexOf(dispatches [][]int64, id int64) int {
	for i, dispatch := range dispatches {
		if len(dispatch) == 1 && dispatch[0] == id {
			return i
		}
	}
	return -1
}

func runSubmissions(t *testing.T, s Scheduler, count int) *recorder {
	t.Helper()
	r := &recorder{sent: make(chan struct{}, 100)}
	s.dispatch = r.send
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { s.Run(ctx); close(stopped) }()
	deadline := time.After(2 * time.Second)
	for range count {
		select {
		case <-r.sent:
		case <-deadline:
			cancel()
			<-stopped
			t.Fatalf("dispatched only %v", r.dispatches)
		}
	}
	cancel()
	<-stopped
	return r
}
