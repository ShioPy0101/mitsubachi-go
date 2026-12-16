package collectionreview

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

type arrival struct {
	after time.Duration
	job   Job
}

// fakePool hands out reviews as they become ready, the way the queue would.
type fakePool struct {
	mu        sync.Mutex
	start     time.Time
	arrivals  []arrival
	leased    map[int64]bool
	released  []int64
	leases    int
	decisions []Decision
}

func (p *fakePool) LeaseReviews(_ context.Context, limit, perOwner int) ([]Job, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.leases++
	var jobs []Job
	owners := map[Owner]int{}
	for _, a := range p.arrivals {
		owner := Owner{a.job.OrganizationID, a.job.MembershipID}
		if p.leased[a.job.ID] || time.Since(p.start) < a.after || len(jobs) == limit || owners[owner] == perOwner {
			continue
		}
		owners[owner]++
		p.leased[a.job.ID] = true
		job := a.job
		job.ReadyAt = p.start.Add(a.after)
		jobs = append(jobs, job)
	}
	return jobs, nil
}
func (p *fakePool) ReleaseReviews(_ context.Context, jobs []Job) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, job := range jobs {
		p.released = append(p.released, job.ID)
	}
	return nil
}
func (p *fakePool) RenewLeases(context.Context, []Job) ([]int64, error) { return nil, nil }
func (p *fakePool) RecordDispatch(_ context.Context, jobs []Job, decision Decision) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.decisions = append(p.decisions, decision)
	return nil
}

type sent struct {
	ids []int64
	at  time.Duration
}

type recorder struct {
	mu    sync.Mutex
	start time.Time
	sent  []sent
	reply func(call int, jobs []*Job) error
}

func (r *recorder) dispatch(_ context.Context, jobs []*Job) (error, error) {
	r.mu.Lock()
	ids := make([]int64, len(jobs))
	for i, job := range jobs {
		ids[i] = job.ID
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	r.sent = append(r.sent, sent{ids, time.Since(r.start)})
	call := len(r.sent)
	r.mu.Unlock()
	if r.reply != nil {
		return r.reply(call, jobs), nil
	}
	return nil, nil
}

func (r *recorder) snapshot() []sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sent(nil), r.sent...)
}

func review(id, organization, member int64) Job {
	return Job{ID: id, Token: "t", TwoStage: true, OrganizationID: organization, MembershipID: member}
}

func newScheduler(pool *fakePool, rec *recorder, stub *groupStub) Scheduler {
	return Scheduler{
		Worker: Worker{Store: stub, Files: stub, AI: stub},
		Pool:   pool, Workers: 2, Documents: 3, Window: 120 * time.Millisecond, HoldQuota: time.Second, Idle: 10 * time.Millisecond,
		dispatch: rec.dispatch,
	}
}

func runFor(t *testing.T, s Scheduler, d time.Duration) {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	s.Run(ctx)
}

func TestThePoolGroupsAnOwnersReviewsAcrossUploadsWithoutExtendingTheWindow(t *testing.T) {
	start := time.Now()
	pool := &fakePool{start: start, leased: map[int64]bool{}, arrivals: []arrival{
		{0, review(1, 7, 70)},
		// Another upload of the same member, 60ms later: joins the group.
		{60 * time.Millisecond, review(2, 7, 70)},
		// Another member of the same organization: never shares.
		{0, review(3, 7, 71)},
		// Arrives after the window of the first group closed.
		{200 * time.Millisecond, review(4, 7, 70)},
	}}
	rec := &recorder{start: start}
	runFor(t, newScheduler(pool, rec, newGroupStub()), 500*time.Millisecond)
	got := rec.snapshot()
	byFirst := map[int64]sent{}
	for _, s := range got {
		byFirst[s.ids[0]] = s
	}
	if len(got) != 3 || len(byFirst[1].ids) != 2 || byFirst[1].ids[1] != 2 || len(byFirst[3].ids) != 1 || len(byFirst[4].ids) != 1 {
		t.Fatalf("unexpected groups: %+v", got)
	}
	// The window counts from review 1 (120ms), not from review 2 (180ms).
	if at := byFirst[1].at; at < 110*time.Millisecond || at > 170*time.Millisecond {
		t.Fatalf("group sent at %v, expected about 120ms", at)
	}
}

func TestAFullGroupIsSentAtOnceAndTheRestKeepsItsWait(t *testing.T) {
	start := time.Now()
	pool := &fakePool{start: start, leased: map[int64]bool{}, arrivals: []arrival{
		{0, review(1, 7, 70)}, {0, review(2, 7, 70)}, {0, review(3, 7, 70)}, {0, review(4, 7, 70)},
	}}
	rec := &recorder{start: start}
	s := newScheduler(pool, rec, newGroupStub())
	s.Window = time.Hour
	runFor(t, s, 200*time.Millisecond)
	got := rec.snapshot()
	// Three fill a request at once; the fourth waits the window (an hour).
	if len(got) != 1 || len(got[0].ids) != 3 || got[0].at > 80*time.Millisecond {
		t.Fatalf("expected one full group sent at once: %+v", got)
	}
	if len(pool.released) != 1 || pool.released[0] != 4 {
		t.Fatalf("the held review must be released on stop: %v", pool.released)
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if len(pool.decisions) != 1 || pool.decisions[0].Reason != "capacity" || len(pool.decisions[0].ID) != 32 {
		t.Fatalf("the decision must be recorded with its reason: %+v", pool.decisions)
	}
}

func TestAShortQuotaWaitHoldsTheGroupAndLetsNewReviewsJoin(t *testing.T) {
	start := time.Now()
	pool := &fakePool{start: start, leased: map[int64]bool{}, arrivals: []arrival{
		{0, review(1, 7, 70)},
		// Ready while the pool waits for the quota.
		{150 * time.Millisecond, review(2, 7, 70)},
	}}
	stub := newGroupStub()
	rec := &recorder{start: start, reply: func(call int, _ []*Job) error {
		if call == 1 {
			return &audioanalysis.GatewayError{RetryAt: time.Now().Add(150 * time.Millisecond), RejectedBeforeInference: true,
				Failure: audioanalysis.Failure{GatewayStatus: 429, Code: "quota_rpm"}}
		}
		return nil
	}}
	s := newScheduler(pool, rec, stub)
	s.Window = 20 * time.Millisecond
	runFor(t, s, 600*time.Millisecond)
	got := rec.snapshot()
	if len(got) != 2 || len(got[1].ids) != 2 || got[1].at < 140*time.Millisecond {
		t.Fatalf("expected the held review to be sent again with the new one after the wait: %+v", got)
	}
	if len(stub.finished) != 0 {
		t.Fatalf("a short wait must not send the reviews back to the queue: %v", stub.finished)
	}
}

func TestALongQuotaWaitPutsTheReviewsBackInTheQueue(t *testing.T) {
	start := time.Now()
	pool := &fakePool{start: start, leased: map[int64]bool{}, arrivals: []arrival{{0, review(1, 7, 70)}}}
	stub := newGroupStub()
	rec := &recorder{start: start, reply: func(int, []*Job) error {
		return &audioanalysis.GatewayError{RetryAt: time.Now().Add(time.Hour), RejectedBeforeInference: true,
			Failure: audioanalysis.Failure{GatewayStatus: 429, Code: "quota_rpd"}}
	}}
	s := newScheduler(pool, rec, stub)
	s.Window = 0
	runFor(t, s, 150*time.Millisecond)
	if stub.finished[1] != "review_provider_failed" || len(rec.snapshot()) != 1 {
		t.Fatalf("expected the review to wait in the queue: %v %+v", stub.finished, rec.snapshot())
	}
}

func TestARequestClosesWhenTheNextReviewWouldExceedItsSegmentsOrBytes(t *testing.T) {
	s := Scheduler{Documents: 5}
	job := func(segments, bytes int) Job { return Job{Segments: segments, TextBytes: bytes} }
	for _, c := range []struct {
		name string
		jobs []Job
		want int
	}{
		{"documents", []Job{job(1, 10), job(1, 10), job(1, 10), job(1, 10), job(1, 10), job(1, 10)}, 5},
		{"segments", []Job{job(60, 100), job(30, 100), job(20, 100)}, 2},
		{"bytes", []Job{job(5, 30_000), job(5, 30_000)}, 1},
		{"a review larger than a request goes alone", []Job{job(150, 100_000), job(1, 10)}, 1},
		{"all fit", []Job{job(10, 1000), job(10, 1000)}, 2},
	} {
		if got := s.fits(c.jobs); got != c.want {
			t.Errorf("%s: took %d, want %d", c.name, got, c.want)
		}
	}
}
