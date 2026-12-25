package transcriptionbatch

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"sort"
	"time"
)

// Scheduler decides when, in which groups and in which order transcription
// batches go to the provider. Ruby only leases ready batches and stores
// outcomes; the Gateway's ledger admits each request.
//
// It leases ready batches in bulk, holds each organization member's batches
// for up to Window so batches arriving shortly after can share one request,
// and hands groups to a fixed pool of Workers. Groups never mix members.
// The member, and before that the organization, whose last request started
// longest ago goes first, so one heavy user does not hold the queue.
//
// Batch submissions are not grouped by time: their recordings finish the
// split at different times, and a window would send them apart. Ruby holds
// them until the whole submission is ready, the Worker plans the fewest
// requests for it (see plan.go), and each planned request is leased and sent
// as it is, at once. Both kinds take turns in the same order.
//
// The database stays authoritative. Every held batch is leased in Ruby, so
// no other process takes it, and a crash only delays it until its lease
// expires. Holding is bounded to what idle workers can send, which keeps
// leases far shorter than their expiry. On shutdown held batches are
// released without using an attempt.
type Scheduler struct {
	Worker     Worker
	Workers    int
	Window     time.Duration
	MaxBatches int
	// Policy is "fair" or "fifo" (lease order only; groups go out in arrival order).
	Policy string
	// Idle is how long to wait before asking again when nothing is ready.
	Idle time.Duration

	// dispatch and clock are replaced in tests.
	dispatch func(context.Context, Dispatch) (time.Time, error)
	clock    func() time.Time
}

type owner struct{ organization, membership int64 }

// groupKey is a member's batches grouped by time, or one planned request.
type groupKey struct {
	owner
	submission, request int64
}

func (k groupKey) planned() bool { return k.submission != 0 }

func keyOf(job Job) groupKey {
	return groupKey{owner{job.OrganizationID, job.MembershipID}, job.SubmissionID, job.DispatchGroup}
}

type held struct {
	jobs  []Job
	since time.Time
}

// maxLease matches Ruby's bound on one bulk lease.
const maxLease = 100

func (s Scheduler) Run(ctx context.Context) {
	now := s.clock
	if now == nil {
		now = time.Now
	}
	send := s.dispatch
	if send == nil {
		send = s.Worker.runDispatch
	}
	work := make(chan Dispatch)
	done := make(chan time.Time, s.Workers)
	finished := make(chan struct{})
	for range s.Workers {
		go func() {
			defer func() { finished <- struct{}{} }()
			for dispatch := range work {
				quotaUntil, err := send(ctx, dispatch)
				if err != nil {
					slog.Warn("audio dispatch could not save its outcome", "dispatch_id", dispatch.ID,
						"batch_count", len(dispatch.Batches))
				}
				done <- quotaUntil
			}
		}()
	}

	idle := s.Workers
	waiting := map[groupKey]*held{}
	served := map[owner]time.Time{}
	organizations := map[int64]time.Time{}
	var gate time.Time
	submissions, _ := s.Worker.Queue.(SubmissionQueue)
	hold := func(jobs []Job) {
		for _, job := range jobs {
			key := keyOf(job)
			if waiting[key] == nil {
				waiting[key] = &held{since: now()}
			}
			waiting[key].jobs = append(waiting[key].jobs, job)
		}
	}
	defer func() {
		close(work)
		for range s.Workers {
			<-finished
		}
		s.release(ctx, waiting)
	}()

	for ctx.Err() == nil {
		// Lease only what idle workers can send: a held batch never waits
		// behind more than one request.
		batches, requests := count(waiting)
		if submissions != nil && idle > requests && !now().Before(gate) {
			lease, cancel := context.WithTimeout(ctx, 10*time.Second)
			s.Worker.planSubmissions(lease, submissions)
			jobs, err := submissions.LeaseRequests(lease, idle-requests)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("planned audio request lease failed")
			}
			hold(jobs)
		}
		if room := idle*s.MaxBatches - batches; room > 0 && !now().Before(gate) {
			lease, cancel := context.WithTimeout(ctx, 10*time.Second)
			jobs, err := s.Worker.Queue.LeaseBatches(lease, Lease{Limit: min(room, maxLease), PerOwner: s.MaxBatches, Order: s.Policy})
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("audio batch lease failed")
			}
			hold(jobs)
		}
		for idle > 0 {
			key, ok := s.next(waiting, served, organizations, now())
			if !ok {
				break
			}
			dispatch := s.take(waiting, key)
			served[key.owner], organizations[key.organization] = now(), now()
			work <- dispatch
			idle--
		}

		wait := s.Idle
		if remaining := gate.Sub(now()); remaining > wait {
			wait = remaining
		}
		for key, group := range waiting {
			if key.planned() {
				// Goes as soon as a worker is free, which wakes the loop.
				continue
			}
			// Ask once more just before the window closes, so batches that
			// arrived meanwhile can join.
			if remaining := group.since.Add(s.Window).Sub(now()); remaining < wait {
				wait = max(remaining, time.Millisecond)
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case quotaUntil := <-done:
			idle++
			if quotaUntil.After(gate) {
				// Every batch shares this provider quota. Until it recovers,
				// leasing more would only defer them again.
				gate = quotaUntil
			}
		case <-timer.C:
		}
		timer.Stop()
	}
}

// next picks the member whose group is ready and who was served least
// recently, first by organization. A group is ready when its window closed
// or it is full.
func (s Scheduler) next(waiting map[groupKey]*held, served map[owner]time.Time, organizations map[int64]time.Time, now time.Time) (groupKey, bool) {
	var ready []groupKey
	for key, group := range waiting {
		if key.planned() || len(group.jobs) >= s.MaxBatches || groupDuration(group.jobs)+GroupPaddingMS+1000 > MaximumMS ||
			!now.Before(group.since.Add(s.Window)) {
			ready = append(ready, key)
		}
	}
	if len(ready) == 0 {
		return groupKey{}, false
	}
	sort.Slice(ready, func(i, j int) bool {
		a, b := ready[i], ready[j]
		if s.Policy != "fifo" {
			if x, y := organizations[a.organization], organizations[b.organization]; !x.Equal(y) {
				return x.Before(y)
			}
			if x, y := served[a.owner], served[b.owner]; !x.Equal(y) {
				return x.Before(y)
			}
		}
		if x, y := waiting[a].since, waiting[b].since; !x.Equal(y) {
			return x.Before(y)
		}
		return waiting[a].jobs[0].ID < waiting[b].jobs[0].ID
	})
	return ready[0], true
}

// take removes the batches of one request from the member's group: as many
// as fit, in lease order. The rest stay held and go next. A planned request
// is within the policy's own number of recordings, so MaxBatches does not
// cut it.
func (s Scheduler) take(waiting map[groupKey]*held, key groupKey) Dispatch {
	group := waiting[key]
	taken := group.jobs[:1]
	for _, job := range group.jobs[1:] {
		// A batch with a saved answer is not sent: it is not grouped.
		if taken[0].Saved != nil || job.Saved != nil ||
			job.AudioSpeed.Value() != taken[0].AudioSpeed.Value() || !key.planned() && len(taken) >= s.MaxBatches || groupDuration(append(taken[:len(taken):len(taken)], job)) >= MaximumMS {
			break
		}
		taken = append(taken, job)
	}
	group.jobs = group.jobs[len(taken):]
	if len(group.jobs) == 0 {
		delete(waiting, key)
	}
	return Dispatch{ID: newDispatchID(), Batches: taken}
}

// release gives held batches back unused when the scheduler stops.
func (s Scheduler) release(ctx context.Context, waiting map[groupKey]*held) {
	var list []Report
	for _, group := range waiting {
		for _, job := range group.jobs {
			list = append(list, Report{ID: job.ID, Token: job.Token, Outcome: "released"})
		}
	}
	if len(list) == 0 {
		return
	}
	release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.Worker.Queue.ReportBatches(release, list); err != nil {
		// The leases expire and the batches run later.
		slog.Warn("audio batch release failed", "batch_count", len(list))
	}
}

// count is how many batches grouped by time and how many planned requests
// are held. Each kind has its own room, so neither keeps the other from
// being leased; next decides which goes first.
func count(waiting map[groupKey]*held) (batches, requests int) {
	for key, group := range waiting {
		if key.planned() {
			requests++
		} else {
			batches += len(group.jobs)
		}
	}
	return batches, requests
}

func newDispatchID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
