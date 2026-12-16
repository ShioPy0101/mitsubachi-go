package collectionreview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"sort"
	"strconv"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// PoolStore leases, returns and renews reviews in bulk. The database stays
// the record of every review: the pool only holds leases.
type PoolStore interface {
	LeaseReviews(ctx context.Context, limit, perOwner int) ([]Job, error)
	ReleaseReviews(ctx context.Context, jobs []Job) error
	RenewLeases(ctx context.Context, jobs []Job) ([]int64, error)
	// RecordDispatch records why and when reviews were sent together.
	RecordDispatch(ctx context.Context, jobs []Job, decision Decision) error
}

// Decision is why the pool sent a group of reviews in one request.
type Decision struct {
	// ID links the reviews sent together, and their saved results.
	ID string
	// Reason is capacity (the request is full), window (the oldest waited
	// the longest allowed), or alone (a review that runs on its own).
	Reason   string
	Waited   time.Duration
	Segments int
	Bytes    int
}

func newDecisionID() string {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return hex.EncodeToString(id)
}

// Owner is the organization member a review belongs to. Requests are only
// ever shared between reviews of the same owner.
type Owner struct {
	OrganizationID int64
	MembershipID   int64
}

// Scheduler keeps the ready reviews in a pool, whatever upload they came
// from, groups them by owner and sends each group's shared requests when it
// is full or its oldest review has waited the window. While the provider
// quota is short it keeps collecting reviews instead of sending.
type Scheduler struct {
	Worker  Worker
	Pool    PoolStore
	Workers int
	// Window is the longest a ready review waits for others of its owner.
	// It counts from the group's oldest review and is not extended when
	// more join.
	Window time.Duration
	// HoldQuota is the longest quota wait the pool sits out holding its
	// reviews. Longer waits put them back in the queue until the quota
	// recovers, as before.
	HoldQuota time.Duration
	// Idle is how often an idle pool looks for ready reviews.
	Idle time.Duration
	// Documents is how many reviews of one owner may share a request
	// (default: the request capacity).
	Documents int

	clock    func() time.Time
	dispatch func(context.Context, []*Job) (error, error)
}

// group is the held reviews of one owner, or one review that runs alone.
type group struct {
	key   string
	owner Owner
	jobs  []Job
	since time.Time
	alone bool
	// full is set when the next review would not have fitted the request.
	full bool
}

type finished struct {
	jobs []Job
	wait error
	err  error
}

// renewEvery keeps held leases (ten minutes) well ahead of expiring.
const renewEvery = 4 * time.Minute

func (s Scheduler) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

func (s Scheduler) run(ctx context.Context, jobs []*Job) (error, error) {
	if s.dispatch != nil {
		return s.dispatch(ctx, jobs)
	}
	return s.Worker.Dispatch(ctx, jobs)
}

// capacity is how many reviews of one owner may share a request.
func (s Scheduler) capacity() int {
	if s.Documents > 0 {
		return s.Documents
	}
	return requestCapacity.Documents
}

// Run schedules until ctx ends, then returns the reviews it still holds.
func (s Scheduler) Run(ctx context.Context) {
	workers := max(s.Workers, 1)
	groups := map[string]*group{}
	done := make(chan finished)
	busy := 0
	var gate time.Time
	var leasedAt time.Time
	renewedAt := s.now()
	for {
		now := s.now()
		held := 0
		for _, g := range groups {
			held += len(g.jobs)
		}
		// Collect ready reviews while there is room, also during a quota wait.
		limit := workers * s.capacity() * 2
		if ctx.Err() == nil && held < limit && now.Sub(leasedAt) >= s.Idle {
			leasedAt = now
			jobs, err := s.Pool.LeaseReviews(ctx, limit-held, s.capacity())
			if err != nil && ctx.Err() == nil {
				slog.Warn("collection reviews could not be leased")
			}
			for _, job := range jobs {
				s.hold(groups, job, now)
			}
		}
		if now.Sub(renewedAt) >= renewEvery {
			renewedAt = now
			s.renew(ctx, groups)
		}
		for ctx.Err() == nil && busy < workers {
			g := s.next(groups, now, gate)
			if g == nil {
				break
			}
			busy++
			decision := Decision{ID: newDecisionID(), Reason: s.reason(g, now), Waited: now.Sub(g.since)}
			for i := range g.jobs {
				items, bytes := g.jobs[i].size()
				decision.Segments, decision.Bytes = decision.Segments+items, decision.Bytes+bytes
				g.jobs[i].DecisionID = decision.ID
			}
			record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if err := s.Pool.RecordDispatch(record, g.jobs, decision); err != nil {
				slog.Warn("collection review dispatch could not be recorded", "review_count", len(g.jobs))
			}
			cancel()
			slog.Info("collection review group dispatched", "organization_id", g.owner.OrganizationID,
				"review_count", len(g.jobs), "waited_ms", decision.Waited.Milliseconds(), "reason", decision.Reason)
			go func(jobs []Job) {
				pointers := make([]*Job, len(jobs))
				for i := range jobs {
					pointers[i] = &jobs[i]
				}
				wait, err := s.run(ctx, pointers)
				done <- finished{jobs: jobs, wait: wait, err: err}
			}(g.jobs)
		}
		if ctx.Err() != nil {
			s.release(ctx, groups)
			for ; busy > 0; busy-- {
				<-done
			}
			return
		}
		wake := s.Idle
		if !gate.IsZero() && gate.After(now) {
			wake = min(wake, gate.Sub(now))
		}
		for _, g := range groups {
			if deadline := g.since.Add(s.Window); deadline.After(now) {
				wake = min(wake, deadline.Sub(now))
			}
		}
		timer := time.NewTimer(max(wake, 10*time.Millisecond))
		select {
		case <-ctx.Done():
		case result := <-done:
			busy--
			if result.wait != nil {
				gate = s.waitOrDefer(ctx, groups, result, gate)
			} else if result.err != nil {
				slog.Info("collection review group finished with failures", "review_count", len(result.jobs))
			}
			// A worker is free: look for more reviews at once.
			leasedAt = time.Time{}
		case <-timer.C:
		}
		timer.Stop()
	}
}

// hold adds a leased review to its owner's group, or to a group of its own
// when it cannot share requests.
func (s Scheduler) hold(groups map[string]*group, job Job, now time.Time) {
	since := job.ReadyAt
	if since.IsZero() || since.After(now) {
		since = now
	}
	owner := Owner{job.OrganizationID, job.MembershipID}
	key := "owner:" + strconv.FormatInt(owner.OrganizationID, 10) + ":" + strconv.FormatInt(owner.MembershipID, 10)
	alone := !s.Worker.integrated(job)
	if alone {
		key = "job:" + strconv.FormatInt(job.ID, 10)
	}
	g := groups[key]
	if g == nil {
		g = &group{key: key, owner: owner, since: since, alone: alone}
		groups[key] = g
	}
	if since.Before(g.since) {
		g.since = since
	}
	// Oldest first: a request takes the longest waiting reviews.
	at := sort.Search(len(g.jobs), func(i int) bool { return job.ReadyAt.Before(g.jobs[i].ReadyAt) })
	g.jobs = append(g.jobs[:at], append([]Job{job}, g.jobs[at:]...)...)
}

// next takes the ready group whose oldest review has waited longest out of
// the pool, so no owner is put off for another's larger groups.
func (s Scheduler) next(groups map[string]*group, now, gate time.Time) *group {
	var ready []*group
	for _, g := range groups {
		applying := g.alone && len(g.jobs[0].Plan) > 0
		if gate.After(now) && !applying {
			// Only work that needs no provider request runs during a quota wait.
			continue
		}
		if g.alone || s.fits(g.jobs) < len(g.jobs) || len(g.jobs) >= s.capacity() || !now.Before(g.since.Add(s.Window)) {
			ready = append(ready, g)
		}
	}
	if len(ready) == 0 {
		return nil
	}
	sort.Slice(ready, func(i, j int) bool {
		if !ready[i].since.Equal(ready[j].since) {
			return ready[i].since.Before(ready[j].since)
		}
		return ready[i].key < ready[j].key
	})
	g := ready[0]
	delete(groups, g.key)
	if taken := s.fits(g.jobs); taken < len(g.jobs) {
		// The rest stay for the next request. Their wait still counts from
		// the group's oldest review, so it is not extended.
		groups[g.key] = &group{key: g.key, owner: g.owner, jobs: g.jobs[taken:], since: g.since}
		g = &group{key: g.key, owner: g.owner, jobs: g.jobs[:taken], since: g.since, full: true}
	}
	return g
}

// fits returns how many of the group's reviews, oldest first, one request
// holds: it closes when the next would exceed the documents, segments or
// bytes of a request. A review larger than a request on its own is sent
// alone, in parts.
func (s Scheduler) fits(jobs []Job) int {
	limit := requestCapacity
	limit.Documents = s.capacity()
	items, bytes := 0, 0
	for i, job := range jobs {
		jobItems, jobBytes := job.size()
		if i == limit.Documents || (i > 0 && (items+jobItems > limit.Items || bytes+jobBytes > limit.Bytes)) {
			return i
		}
		items, bytes = items+jobItems, bytes+jobBytes
	}
	return len(jobs)
}

// reason says why a group was sent, for the log.
func (s Scheduler) reason(g *group, now time.Time) string {
	switch {
	case g.alone:
		return "alone"
	case g.full || len(g.jobs) >= s.capacity():
		return "capacity"
	case !now.Before(g.since.Add(s.Window)):
		return "window"
	}
	return "ready"
}

// waitOrDefer holds a group that has to wait for a short quota wait, and
// returns the new gate; a longer wait goes back to the queue.
func (s Scheduler) waitOrDefer(ctx context.Context, groups map[string]*group, result finished, gate time.Time) time.Time {
	now := s.now()
	retryAt, ok := audioanalysis.QuotaWait(result.wait, now)
	if !ok || retryAt.Sub(now) > s.HoldQuota {
		pointers := make([]*Job, len(result.jobs))
		for i := range result.jobs {
			pointers[i] = &result.jobs[i]
		}
		if err := s.Worker.Defer(ctx, pointers, result.wait); err != nil {
			slog.Warn("collection reviews could not be deferred", "review_count", len(result.jobs))
		}
		return gate
	}
	for _, job := range result.jobs {
		s.hold(groups, job, now)
	}
	if retryAt.After(gate) {
		gate = retryAt
	}
	slog.Info("collection review pool waits for the provider quota", "review_count", len(result.jobs),
		"wait_ms", retryAt.Sub(now).Milliseconds())
	return gate
}

// renew extends the leases of the held reviews and drops any it lost.
func (s Scheduler) renew(ctx context.Context, groups map[string]*group) {
	var jobs []Job
	for _, g := range groups {
		jobs = append(jobs, g.jobs...)
	}
	if len(jobs) == 0 {
		return
	}
	lost, err := s.Pool.RenewLeases(ctx, jobs)
	if err != nil {
		return
	}
	gone := map[int64]bool{}
	for _, id := range lost {
		gone[id] = true
	}
	for key, g := range groups {
		kept := g.jobs[:0]
		for _, job := range g.jobs {
			if !gone[job.ID] {
				kept = append(kept, job)
			}
		}
		g.jobs = kept
		if len(kept) == 0 {
			delete(groups, key)
		}
	}
}

// release returns the reviews that never started to the queue.
func (s Scheduler) release(ctx context.Context, groups map[string]*group) {
	var jobs []Job
	for _, g := range groups {
		jobs = append(jobs, g.jobs...)
	}
	if len(jobs) == 0 {
		return
	}
	release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.Pool.ReleaseReviews(release, jobs); err != nil {
		slog.Warn("held collection reviews could not be released", "review_count", len(jobs))
	}
}
