package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The map step sends several chunks at once (2026-12, LLM_PARALLEL_DESIGN.md
// 2.2 (a) "ステップ内ファンアウト", MODEL_ASSIGNMENT_DESIGN.md 2.5 / 3).
//
// One step holds the run's lease as before. Within it, one goroutine (the
// dispatcher) reserves a free provider for each pending chunk in index order
// (llm.Chain.Reserve: chain order, RPM/TPM spacing, 429 stops in llm_state,
// in-flight caps), sends the request from a goroutine of its own, and does
// every database write itself as the replies come back: DoneChunk for a
// result, SplitChunk for a reply cut off at max_tokens or for a piece cut
// to fit a smaller provider. Nothing sleeps with no request in flight:
// while requests fly the dispatcher also wakes when the next provider's
// spacing ends, and it stops starting requests after MapStepWindow, waits
// for the ones in flight and ends the step (other runs get their turn; the
// next step of this run follows at once, or when a provider is free).
//
// When every provider that fits a chunk is busy, a free smaller one (say
// Groq beside Mistral) takes a piece split off the chunk: as many notes as
// its input budget and output limit allow (ReserveSmaller, asymmetric split,
// design 2.5). The remainder stays pending for the next free provider.
//
// What a chunk produces does not depend on which step or goroutine mapped
// it: results are stored per chunk index and read back in index order
// (ChunkResults), so as long as the chunks are the same, the reduce input
// is the same as with one request at a time. "parallel": 1 restores one
// chunk per step.

// mapStepWindow: how long one map step keeps starting new requests.
const mapStepWindow = 60 * time.Second

// mapJob is a pending chunk being mapped in this step.
type mapJob struct {
	idx     int
	ids     []string        // the chunk's notes (those still included), in order
	failed  map[string]bool // providers that failed it this step (other than by a stop)
	tries   int             // replies that were not valid JSON
	lastErr error
}

type mapReply struct {
	job      *mapJob
	provider string
	res      *llm.Response
	err      error
}

type mapper struct {
	e       *Engine
	run     *store.Run
	byID    map[string]norm.NormNote
	system  string
	backlog int
}

func (e *Engine) stepMap(ctx context.Context, r *store.Run) error {
	chunks, err := e.Store.PendingChunks(ctx, r.ID)
	if err != nil {
		return err
	}
	if len(chunks) == 0 {
		return e.Store.Advance(ctx, r.ID, store.StateReducing, nil, 0)
	}
	all, err := e.included(ctx, r.ID) // once per step, shared by every chunk
	if err != nil {
		return err
	}
	m := &mapper{e: e, run: r, byID: make(map[string]norm.NormNote, len(all)), system: promptsFor(r.Lang).mapSystem}
	for _, n := range all {
		m.byID[n.Ref()] = n
	}
	bare := bareRefs(all)
	if e.LLM.HasConditional() {
		if m.backlog, err = e.Store.LLMBacklog(ctx); err != nil {
			return err
		}
	}
	var queue []*mapJob
	for _, c := range chunks {
		var ids []string
		_ = json.Unmarshal([]byte(c.NoteIDs), &ids)
		j := &mapJob{idx: c.Idx, failed: map[string]bool{}}
		for _, id := range ids {
			// a chunk stored before references carried the
			// source holds bare ids; resolve while unique
			if ref, ok := bare[id]; ok {
				id = ref
			}
			if _, ok := m.byID[id]; ok {
				j.ids = append(j.ids, id)
			}
		}
		if len(j.ids) == 0 {
			if err := e.Store.DoneChunk(ctx, r.ID, c.Idx, `{"topics":[]}`); err != nil {
				return err
			}
			continue
		}
		queue = append(queue, j)
	}
	if len(queue) == 0 {
		return e.Store.Advance(ctx, r.ID, store.StateMapping, nil, 0)
	}
	return m.dispatch(ctx, queue)
}

// needOutput is the max_output_tokens a reply for n notes needs: the
// inverse of AutoChunkNotes (0 = any, for chunk_notes set by hand).
func (m *mapper) needOutput(n int) int {
	if m.e.Opt.ChunkNotes > 0 || n <= AutoChunkNotes(0) {
		return 0
	}
	return autoChunkBase + autoChunkPerNote*n
}

// request builds the map request for ids, numbering the notes 1..n.
func (m *mapper) request(ids []string) (llm.Request, map[string]string, map[string]bool) {
	lines := make([]string, 0, len(ids))
	byRef := make(map[string]string, len(ids))
	valid := make(map[string]bool, len(ids))
	needLocal := false
	for i, id := range ids {
		n := m.byID[id]
		ref := strconv.Itoa(i + 1)
		byRef[ref] = id
		valid[id] = true
		if n.NeedsLocal() {
			needLocal = true
		}
		lines = append(lines, norm.LineRef(n, ref))
	}
	input := strings.Join(lines, "\n")
	return llm.Request{
		Messages:         []llm.Message{{Role: "system", Content: m.system}, {Role: "user", Content: input}},
		EstInputTokens:   norm.EstimateTokens(input) + promptOverhead,
		NeedOutputTokens: m.needOutput(len(ids)),
		RequireLocal:     needLocal,
		Stage:            llm.StageMap,
		Backlog:          m.backlog,
	}, byRef, valid
}

// dispatch maps the queued chunks, several at once, until the window ends
// or nothing more can start, and records the outcome of the step.
func (m *mapper) dispatch(ctx context.Context, queue []*mapJob) error {
	e := m.e
	fan := e.LLM.Fanout(e.Opt.Parallel)
	deadline := time.Now().Add(e.Opt.MapStepWindow)
	sendCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	replies := make(chan mapReply, fan) // in flight never exceeds fan: senders never block
	inflight := 0
	progress := false // a chunk was finished or split this step
	finished := false // for fan == 1: one chunk per step, as before
	var wait *llm.ErrBudget
	var stuckErr, lastErr, fatal error

	for {
		launch := fatal == nil && ctx.Err() == nil && time.Now().Before(deadline) && !(fan == 1 && finished)
		if launch {
			wait, stuckErr = nil, nil
			var keep []*mapJob
			for qi, j := range queue {
				if inflight >= fan || fatal != nil {
					keep = append(keep, queue[qi:]...)
					break
				}
				sent, left, b, stuck, err := m.start(ctx, sendCtx, j, replies)
				if err != nil {
					fatal = err
					keep = append(keep, j)
					continue
				}
				if sent {
					inflight++
				}
				if left != nil {
					keep = append(keep, left)
				}
				if b != nil {
					wait = mergeWait(wait, b)
				}
				if stuck {
					stuckErr = j.lastErr
					if stuckErr == nil {
						stuckErr = llm.ErrNoProvider
					}
				}
			}
			queue = keep
		}
		if inflight == 0 {
			break
		}
		if fatal != nil {
			cancel() // what is in flight is lost anyway; stop waiting for it
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if launch && len(queue) > 0 && inflight < fan && wait != nil && wait.RetryAt.Before(deadline) {
			timer = time.NewTimer(max(time.Until(wait.RetryAt), 10*time.Millisecond))
			tick = timer.C
		}
		select {
		case d := <-replies:
			inflight--
			if fatal != nil {
				break
			}
			left, done, err := m.handle(ctx, d)
			if err != nil {
				fatal = err
				break
			}
			if done {
				progress, finished = true, true
			}
			if d.err != nil && !errors.Is(d.err, llm.ErrTruncated) {
				lastErr = d.err
			}
			queue = insertJobs(queue, left...)
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
	}

	switch {
	case fatal != nil:
		return fatal
	case ctx.Err() != nil:
		return ctx.Err()
	case len(queue) == 0:
		return e.Store.Advance(ctx, m.run.ID, store.StateMapping, nil, 0) // the next step goes on to reduce
	case progress:
		var next int64
		if wait != nil {
			next = wait.RetryAt.UnixMilli()
		}
		return e.Store.Advance(ctx, m.run.ID, store.StateMapping, nil, next)
	case wait != nil:
		return wait // deferred until a provider is free (handleErr)
	case stuckErr != nil:
		return stuckErr
	case lastErr != nil:
		return lastErr
	}
	return e.Store.Advance(ctx, m.run.ID, store.StateMapping, nil, 0)
}

// start tries to send job j now. It reports whether a request went out,
// the job still waiting afterwards (j itself, the remainder of a split, or
// nil), when a provider will be free if none is, whether no provider can
// take j at all this step, and a fatal error.
func (m *mapper) start(ctx, sendCtx context.Context, j *mapJob, out chan<- mapReply) (sent bool, left *mapJob, wait *llm.ErrBudget, stuck bool, err error) {
	req, _, _ := m.request(j.ids)
	slot, err := m.e.LLM.Reserve(ctx, req, j.failed)
	if err == nil {
		m.send(sendCtx, slot, j, req, out)
		return true, nil, nil, false, nil
	}
	var b *llm.ErrBudget
	if !errors.As(err, &b) && !errors.Is(err, llm.ErrNoProvider) {
		return false, j, nil, false, err
	}
	// every provider that fits the whole chunk is busy (or none fits): a
	// free smaller one takes a piece of it
	if len(j.ids) >= 2 {
		sent, rest, b2, perr := m.startPiece(ctx, sendCtx, j, req, out)
		if perr != nil {
			return false, j, nil, false, perr
		}
		if sent {
			return true, rest, nil, false, nil
		}
		b = mergeWait(b, b2)
	}
	if b != nil {
		return false, j, b, false, nil
	}
	return false, j, nil, true, nil
}

// startPiece reserves a free provider smaller than j needs, cuts off the
// first notes of j that fit it, and sends them as the chunk j (the rest
// becomes a new pending chunk, returned).
func (m *mapper) startPiece(ctx, sendCtx context.Context, j *mapJob, full llm.Request, out chan<- mapReply) (bool, *mapJob, *llm.ErrBudget, error) {
	first := norm.EstimateTokens(norm.LineRef(m.byID[j.ids[0]], "1")) + promptOverhead
	slot, err := m.e.LLM.ReserveSmaller(ctx, llm.Request{RequireLocal: full.RequireLocal, Stage: llm.StageMap, Backlog: m.backlog}, first, j.failed)
	var b *llm.ErrBudget
	switch {
	case errors.As(err, &b):
		return false, nil, b, nil
	case errors.Is(err, llm.ErrNoProvider):
		return false, nil, nil, nil
	case err != nil:
		return false, nil, nil, err
	}
	k := m.fit(j.ids, slot)
	if k >= len(j.ids) { // it fits after all (the reply-size test was the obstacle)
		req, _, _ := m.request(j.ids)
		m.send(sendCtx, slot, j, req, out)
		return true, nil, nil, nil
	}
	idx, err := m.e.Store.SplitChunk(ctx, m.run.ID, j.idx, j.ids[:k], j.ids[k:])
	if err != nil {
		slot.Release()
		return false, nil, nil, err
	}
	rest := &mapJob{idx: idx, ids: append([]string(nil), j.ids[k:]...), failed: map[string]bool{}}
	for p := range j.failed {
		rest.failed[p] = true
	}
	m.e.Log.Debug("map chunk split for a smaller provider", "run", m.run.ID, "chunk", j.idx, "provider", slot.Provider(), "notes", k, "rest", len(rest.ids), "rest_chunk", idx)
	j.ids = j.ids[:k:k]
	req, _, _ := m.request(j.ids)
	m.send(sendCtx, slot, j, req, out)
	return true, rest, nil, nil
}

// fit is how many of the first ids fit the slot: its input budget and, for
// automatic chunk sizes, the notes its max_output_tokens can answer for.
// At least 1 (ReserveSmaller made room for the first note).
func (m *mapper) fit(ids []string, slot *llm.Slot) int {
	budget := slot.InputBudget() - promptOverhead
	maxNotes := m.e.Opt.ChunkNotes
	if maxNotes <= 0 {
		maxNotes = AutoChunkNotes(slot.MaxOutputTokens())
	}
	used := 0
	for i, id := range ids {
		t := norm.EstimateTokens(norm.LineRef(m.byID[id], strconv.Itoa(i+1)))
		if i >= maxNotes || used+t > budget {
			return max(i, 1)
		}
		used += t
	}
	return len(ids)
}

func (m *mapper) send(ctx context.Context, slot *llm.Slot, j *mapJob, req llm.Request, out chan<- mapReply) {
	go func() {
		res, err := slot.Send(ctx, req.Messages)
		out <- mapReply{job: j, provider: slot.Provider(), res: res, err: err}
	}()
}

// handle records one reply. It returns the jobs to queue again, whether the
// chunk was finished or split (progress), and a fatal error.
func (m *mapper) handle(ctx context.Context, d mapReply) ([]*mapJob, bool, error) {
	e, j := m.e, d.job
	var se *llm.SendError
	if d.err == nil {
		e.recordUsage(m.run.ID, d.provider, d.res)
	} else if errors.As(d.err, &se) {
		e.recordUsage(m.run.ID, se.Provider, nil)
	}
	switch {
	case d.err == nil:
	case errors.Is(d.err, llm.ErrTruncated):
		// the reply did not fit in max_output_tokens: split the chunk in
		// two and map the halves separately (a single note is dropped)
		if len(j.ids) >= 2 {
			e.Log.Warn("map chunk split: reply truncated", "run", m.run.ID, "chunk", j.idx, "notes", len(j.ids), "provider", d.provider)
			h := len(j.ids) / 2
			idx, err := e.Store.SplitChunk(ctx, m.run.ID, j.idx, j.ids[:h], j.ids[h:])
			if err != nil {
				return nil, false, err
			}
			rest := &mapJob{idx: idx, ids: append([]string(nil), j.ids[h:]...), failed: map[string]bool{}}
			j.ids = j.ids[:h:h]
			j.tries = 0
			return []*mapJob{j, rest}, true, nil
		}
		return nil, true, m.drop(ctx, j)
	case errors.As(d.err, &se):
		if !se.Stopped {
			j.failed[se.Provider] = true
			j.lastErr = d.err
		}
		// a stopped provider is in llm_state now: Reserve passes it over
		return []*mapJob{j}, false, nil
	default:
		return nil, false, d.err // the stop could not be recorded
	}
	_, byRef, valid := m.request(j.ids)
	var out mapOut
	if decode(d.res.Content, &out) != nil {
		j.tries++
		if j.tries > jsonRetries {
			return nil, true, m.drop(ctx, j)
		}
		e.Log.Info("map chunk reply not valid JSON; asking again", "run", m.run.ID, "chunk", j.idx,
			"provider", d.provider, "try", j.tries)
		return []*mapJob{j}, false, nil // ask again (on whichever provider is free)
	}
	clean := mapOut{}
	for _, t := range out.Topics {
		t.NoteIDs = filterIDs(resolveRefs(t.NoteIDs, byRef), valid, 0)
		if len(t.NoteIDs) == 0 || strings.TrimSpace(t.Title) == "" {
			continue // hallucinated or empty topic
		}
		if t.Weight < 1 || t.Weight > 5 {
			t.Weight = 1
		}
		clean.Topics = append(clean.Topics, t)
	}
	js, _ := json.Marshal(clean)
	e.Log.Debug("map chunk done", "run", m.run.ID, "chunk", j.idx, "notes", len(j.ids), "provider", d.provider)
	return nil, true, e.Store.DoneChunk(ctx, m.run.ID, j.idx, string(js))
}

// drop records a chunk the model could not produce valid JSON for after
// the retries: the run goes on without it (the result records it).
func (m *mapper) drop(ctx context.Context, j *mapJob) error {
	m.e.Log.Warn("map chunk dropped: no valid JSON", "run", m.run.ID, "chunk", j.idx)
	return m.e.Store.DoneChunk(ctx, m.run.ID, j.idx, `{"topics":[],"failed":true}`)
}

// insertJobs adds jobs to the queue keeping it in chunk index order.
func insertJobs(q []*mapJob, js ...*mapJob) []*mapJob {
	for _, j := range js {
		i := len(q)
		for i > 0 && q[i-1].idx > j.idx {
			i--
		}
		q = append(q, nil)
		copy(q[i+1:], q[i:])
		q[i] = j
	}
	return q
}

// mergeWait combines two waits: the earlier time; Disabled only when both
// are (nil counts as absent).
func mergeWait(a, b *llm.ErrBudget) *llm.ErrBudget {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	out := *a
	if b.RetryAt.Before(out.RetryAt) {
		out.RetryAt = b.RetryAt
	}
	out.Disabled = a.Disabled && b.Disabled
	out.Busy = append(append([]string(nil), a.Busy...), b.Busy...)
	return &out
}
