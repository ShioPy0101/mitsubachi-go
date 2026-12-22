package transcriptionbatch

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func batchOf(id, organization, membership int64) Job {
	return Job{ID: id, OrganizationID: organization, MembershipID: membership, DurationMS: 1000, Token: "t",
		SourcePath: "/s", Parts: []audio.RecognitionPart{{EndMS: 1000, SourceEndMS: 1000}}}
}

type recorder struct {
	mu         sync.Mutex
	dispatches [][]int64
	quotaUntil time.Time
	sent       chan struct{}
}

func (r *recorder) send(_ context.Context, dispatch Dispatch) (time.Time, error) {
	r.mu.Lock()
	ids := make([]int64, len(dispatch.Batches))
	for i, job := range dispatch.Batches {
		ids[i] = job.ID
	}
	r.dispatches = append(r.dispatches, ids)
	until := r.quotaUntil
	r.mu.Unlock()
	r.sent <- struct{}{}
	return until, nil
}

func runScheduler(t *testing.T, s Scheduler, until func(*recorder) bool) (*recorder, *fakeQueue) {
	t.Helper()
	r := &recorder{sent: make(chan struct{}, 100)}
	s.dispatch = r.send
	queue := s.Worker.Queue.(*fakeQueue)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { s.Run(ctx); close(stopped) }()
	deadline := time.After(2 * time.Second)
	for {
		r.mu.Lock()
		done := until(r)
		r.mu.Unlock()
		if done {
			break
		}
		select {
		case <-r.sent:
		case <-deadline:
			cancel()
			<-stopped
			t.Fatalf("scheduler did not dispatch as expected: %v", r.dispatches)
		}
	}
	cancel()
	<-stopped
	return r, queue
}

func TestSchedulerHoldsAMembersBatchesForTheWindowAndNeverMixesMembers(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{
		{batchOf(1, 1, 10)},
		// Arrive while the first is held: same member joins, others do not.
		{batchOf(2, 1, 10), batchOf(3, 1, 11), batchOf(4, 2, 20)},
	}}
	s := Scheduler{Worker: Worker{Queue: queue}, Workers: 1, Window: 60 * time.Millisecond, MaxBatches: 20, Idle: 10 * time.Millisecond}
	r, _ := runScheduler(t, s, func(r *recorder) bool { return len(r.dispatches) == 3 })
	// Member 10 goes first (held longest); then organization 2, never served,
	// before member 11 of the organization just served.
	if want := [][]int64{{1, 2}, {4}, {3}}; !reflect.DeepEqual(r.dispatches, want) {
		t.Fatalf("dispatches %v, want %v", r.dispatches, want)
	}
}

func TestSchedulerSendsAFullGroupAtOnceAndSplitsAtTheBatchLimit(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{{batchOf(1, 1, 10), batchOf(2, 1, 10), batchOf(3, 1, 10)}}}
	s := Scheduler{Worker: Worker{Queue: queue}, Workers: 2, Window: time.Hour, MaxBatches: 2, Idle: 10 * time.Millisecond}
	r, _ := runScheduler(t, s, func(r *recorder) bool { return len(r.dispatches) == 1 })
	if want := [][]int64{{1, 2}}; !reflect.DeepEqual(r.dispatches, want) {
		t.Fatalf("a full group must not wait for the window: %v", r.dispatches)
	}
	if queue.leases[0].Limit != 4 || queue.leases[0].PerOwner != 2 {
		t.Fatalf("lease must be bounded by idle workers: %+v", queue.leases[0])
	}
}

func TestSchedulerStopsLeasingUntilTheQuotaRecoversAndReleasesHeldBatches(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{{batchOf(1, 1, 10)}, {batchOf(2, 1, 10)}}}
	s := Scheduler{Worker: Worker{Queue: queue}, Workers: 1, Window: 0, MaxBatches: 20, Idle: 5 * time.Millisecond}
	r := &recorder{sent: make(chan struct{}, 10), quotaUntil: time.Now().Add(time.Hour)}
	s.dispatch = r.send
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { s.Run(ctx); close(stopped) }()
	<-r.sent
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-stopped
	if len(r.dispatches) != 1 || len(queue.groups) != 1 {
		t.Fatalf("leased during a quota wait: dispatches=%v remaining=%d", r.dispatches, len(queue.groups))
	}

	// Batches held when the scheduler stops go back unused.
	queue = &fakeQueue{groups: [][]Job{{batchOf(5, 1, 10)}}}
	s = Scheduler{Worker: Worker{Queue: queue}, Workers: 1, Window: time.Hour, MaxBatches: 20, Idle: 5 * time.Millisecond}
	s.dispatch = r.send
	ctx, cancel = context.WithCancel(context.Background())
	stopped = make(chan struct{})
	go func() { s.Run(ctx); close(stopped) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	<-stopped
	if !reflect.DeepEqual(queue.released, []int64{5}) {
		t.Fatalf("held batch was not released: %v", queue.released)
	}
}
