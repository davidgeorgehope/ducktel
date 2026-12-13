package writer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"
)

type Writer struct {
	dataDir       string
	flushInterval time.Duration
	bufferSize    int

	mu        sync.Mutex
	flushMu   sync.Mutex // serializes Flush; not w.mu, and never taken under it
	traces    []TraceSpan
	logs      []LogRecord
	metrics   []MetricPoint
	retention time.Duration // 0 disables; guarded by mu, see SetRetention
	quiet     bool          // no log line per successful flush; see SetQuiet

	// onError, if set, is called for flush failures that happen on the
	// background ticker or at shutdown. Those paths have no caller to return
	// an error to, so without this a failing writer would look healthy while
	// dropping data.
	onError func(error)

	stopCh chan struct{}
	done   chan struct{}

	// ctx is cancelled by Stop so an in-flight maintenance pass can return
	// at its next check instead of running to completion. Compaction is
	// crash-safe to abort: the temp file is removed and the sources stay.
	ctx    context.Context
	cancel context.CancelFunc

	// maintenance runs in its own goroutine so a long pass never stalls the
	// flush ticker. maintRunning drops ticks that arrive during a pass rather
	// than queueing passes that would repeat the same work.
	maintRunning atomic.Bool
	maintWG      sync.WaitGroup
}

func New(dataDir string, flushInterval time.Duration, bufferSize int) *Writer {
	ctx, cancel := context.WithCancel(context.Background())
	return &Writer{
		dataDir:       dataDir,
		flushInterval: flushInterval,
		bufferSize:    bufferSize,
		stopCh:        make(chan struct{}),
		done:          make(chan struct{}),
		ctx:           ctx,
		cancel:        cancel,
	}
}

// SetQuiet stops logging one line per successful flush; failures still log.
// Call before Start.
func (w *Writer) SetQuiet(q bool) { w.quiet = q }

// OnError registers a callback for flush errors raised on background paths.
func (w *Writer) OnError(fn func(error)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onError = fn
}

// SetRetention enables a periodic sweep that deletes whole date-partition
// directories older than d. Zero (the default) disables it: data
// accumulates indefinitely unless this is called with a positive duration.
// Must be called before Start for the background ticker to pick it up.
func (w *Writer) SetRetention(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.retention = d
}

func (w *Writer) report(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	fn := w.onError
	w.mu.Unlock()
	if fn != nil {
		fn(err)
	}
}

func (w *Writer) DataDir() string {
	return w.dataDir
}

func (w *Writer) Add(spans []TraceSpan) {
	w.mu.Lock()
	w.traces = append(w.traces, spans...)
	shouldFlush := len(w.traces) >= w.bufferSize
	w.mu.Unlock()

	if shouldFlush {
		w.report(w.Flush())
	}
}

func (w *Writer) AddLogs(records []LogRecord) {
	w.mu.Lock()
	w.logs = append(w.logs, records...)
	shouldFlush := len(w.logs) >= w.bufferSize
	w.mu.Unlock()

	if shouldFlush {
		w.report(w.Flush())
	}
}

func (w *Writer) AddMetrics(points []MetricPoint) {
	w.mu.Lock()
	w.metrics = append(w.metrics, points...)
	shouldFlush := len(w.metrics) >= w.bufferSize
	w.mu.Unlock()

	if shouldFlush {
		w.report(w.Flush())
	}
}

// Flush writes all buffered records to disk, one file per signal.
//
// Records are taken off the buffer up front and put back if their write fails,
// so a transient error (full disk, permission blip) retries next time instead
// of discarding them. Successes are logged with counts and bytes so the
// process log answers "is it flushing, and how much?" without extra tooling.
func (w *Writer) Flush() error {
	// A second call must not return while this one still holds the snapshot.
	// An empty buffer means the records are in this call, not that they are
	// already on disk.
	w.flushMu.Lock()
	defer w.flushMu.Unlock()

	w.mu.Lock()
	traces := w.traces
	logs := w.logs
	metrics := w.metrics
	w.traces, w.logs, w.metrics = nil, nil, nil
	w.mu.Unlock()

	if len(traces) == 0 && len(logs) == 0 && len(metrics) == 0 {
		// Nothing to do. Not logged: at a 30s interval this would be noise on
		// an idle instance, and the absence of flush lines is itself the signal.
		return nil
	}

	started := time.Now()
	var firstErr error

	// writeParquet is called WITHOUT holding w.mu: it does filesystem I/O and
	// must not block Add(). The requeue on failure re-acquires the lock — so
	// the requeue closure below must NOT take it again (sync.Mutex is not
	// reentrant; nesting the lock deadlocks).
	flushOne := func(signal string, n int, write func() (string, error), requeueInto func(int) int) {
		path, err := write()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			dropped := requeueInto(n)
			w.noteDropped(signal, dropped)
			log.Printf("flush: %s FAILED (%d record(s) requeued): %v", signal, n, err)
			return
		}
		if !w.quiet {
			log.Printf("flush: %s wrote %d record(s) to %s (%s)",
				signal, n, path, time.Since(started).Round(time.Millisecond))
		}
	}

	if len(traces) > 0 {
		flushOne("traces", len(traces), func() (string, error) {
			return writeParquet(w.dataDir, "traces", traces)
		}, func(int) int {
			w.mu.Lock()
			defer w.mu.Unlock()
			return requeue(&w.traces, traces)
		})
	}
	if len(logs) > 0 {
		flushOne("logs", len(logs), func() (string, error) {
			return writeParquet(w.dataDir, "logs", logs)
		}, func(int) int {
			w.mu.Lock()
			defer w.mu.Unlock()
			return requeue(&w.logs, logs)
		})
	}
	if len(metrics) > 0 {
		flushOne("metrics", len(metrics), func() (string, error) {
			return writeParquet(w.dataDir, "metrics", metrics)
		}, func(int) int {
			w.mu.Lock()
			defer w.mu.Unlock()
			return requeue(&w.metrics, metrics)
		})
	}

	return firstErr
}

// noteDropped reports records discarded because the retry buffer was full.
// Dropping is deliberate backpressure, but it must never be silent.
func (w *Writer) noteDropped(signal string, dropped int) {
	if dropped > 0 {
		w.report(fmt.Errorf("dropped %d %s record(s): flush buffer full", dropped, signal))
	}
}

// maxBuffered bounds how many records a signal may hold while flushes keep
// failing. Retrying forever would grow the buffer without limit and OOM a
// long-running serve process, so past this point the oldest records are
// dropped and the loss is reported rather than hidden.
const maxBuffered = 500_000

// requeue puts failed records back at the head of a signal's buffer, trimming
// from the front once the buffer exceeds maxBuffered.
func requeue[T any](buf *[]T, records []T) (dropped int) {
	merged := append(records, *buf...)
	if len(merged) > maxBuffered {
		dropped = len(merged) - maxBuffered
		merged = merged[dropped:]
	}
	*buf = merged
	return dropped
}

// writerOptions are the parquet writer options shared by every writer in this
// package: the per-flush writer in writeParquet and the compaction writers in
// compaction.go. Callers append their own options (MaxRowsPerRowGroup); these
// are the defaults none of them should forget.
//
// Dictionary encoding (the `dict` tags in schema.go) plus zstd is the win on
// telemetry data. Measured on one
// real day of metrics (260k rows): PLAIN and uncompressed wrote 139 MB, and
// dictionary encoding alone brought that to 11.7 MB with an 18x faster
// full-column read. Adding zstd (SpeedFastest) at the same read speed took it
// to 2.4 MB, and writing a whole day at that level costs about 0.1 s.
//
// No DictionaryMaxBytes. It was set to 1 MiB to bound the writer's memory on
// a high-cardinality column, but in parquet-go v0.28.0 a column that passes
// the cap and falls back to PLAIN is written with another column's values
// from that row on: on real data, span attributes were replaced by resource
// attributes in the late hours of a compacted day (TestMergeKeepsValues).
// The dictionary is bounded anyway: per-flush files are small, and every
// merge caps a row group at compactRowGroupRows.
func writerOptions() []parquet.WriterOption {
	return []parquet.WriterOption{
		parquet.Compression(&zstd.Codec{Level: zstd.SpeedFastest}),
	}
}

// writeParquet serializes records to a new Parquet file. The data is written to
// a temporary file in the same directory, fsync'd, and only then renamed into
// place. Rename is atomic within a filesystem, so a crash or an error mid-write
// can never leave a partial .parquet for the query glob to read — a truncated
// file is silently reported as zero rows by DuckDB rather than raising, which
// would make the loss invisible.
func writeParquet[T any](dataDir, signal string, records []T) (string, error) {
	now := time.Now().UTC()
	dir := filepath.Join(dataDir, signal, now.Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating %s dir: %w", signal, err)
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := tmp.Name()
	// Best-effort cleanup if we bail before the rename succeeds.
	defer os.Remove(tmpPath)

	pw := parquet.NewGenericWriter[T](tmp, writerOptions()...)
	if _, err := pw.Write(records); err != nil {
		tmp.Close()
		return "", fmt.Errorf("writing %s: %w", signal, err)
	}
	if err := pw.Close(); err != nil {
		tmp.Close()
		return "", fmt.Errorf("closing parquet writer: %w", err)
	}
	// Flush the file's contents before the rename makes it visible.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", fmt.Errorf("syncing %s: %w", signal, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("closing %s: %w", signal, err)
	}

	return commitTemp(dir, signal, tmpPath, now)
}

// commitLocks serializes the stat-and-rename that publishes one directory's
// flush file. writeParquet runs without w.mu, so two flushes can both observe
// the same free HH-MM[-n] name. os.Rename then replaces the first file and
// that batch is gone, while both Flush calls return nil.
var commitLocks sync.Map

func lockCommit(dir string) func() {
	v, _ := commitLocks.LoadOrStore(dir, new(sync.Mutex))
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// commitTestHook runs after the batch has left the buffer and before the
// rename publishes it. Tests hold a flush open there. It must not call Flush.
// Production leaves it nil.
var commitTestHook func()

func commitTemp(dir, signal, tmpPath string, now time.Time) (string, error) {
	if commitTestHook != nil {
		commitTestHook()
	}
	unlock := lockCommit(dir)
	defer unlock()
	path, err := nextPath(dir, now)
	if err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", fmt.Errorf("committing %s: %w", signal, err)
	}
	return path, nil
}

// nextPath picks the first unused HH-MM[-n].parquet name in dir.
func nextPath(dir string, now time.Time) (string, error) {
	base := now.Format("15-04")
	path := filepath.Join(dir, base+".parquet")
	for i := 1; ; i++ {
		_, err := os.Stat(path)
		if os.IsNotExist(err) {
			return path, nil
		}
		if err != nil {
			return "", fmt.Errorf("checking %s: %w", path, err)
		}
		path = filepath.Join(dir, fmt.Sprintf("%s-%d.parquet", base, i))
	}
}

// maintenanceInterval is fixed regardless of flush-interval: retention and day
// compaction are cheap no-ops when there is nothing to do, so a ten-minute
// check keeps hourly compaction close behind the closing hour instead of
// leaving today's and yesterday's data fragmented for up to an hour.
const maintenanceInterval = 10 * time.Minute

// maintenance runs the housekeeping: retention pruning (a no-op while
// retention is disabled), compaction of closed hours of today and yesterday,
// and compaction of past days' per-flush files. All are crash-safe and cheap
// no-ops when there is nothing to do.
//
// A cancellation is expected during shutdown, not a failure: it is logged once
// and not passed to onError.
func (w *Writer) maintenance(ctx context.Context) {
	if w.reportMaintenance(w.pruneOldData(ctx)) {
		return
	}
	if ctx.Err() != nil {
		return
	}
	if w.reportMaintenance(w.compactHours(ctx, time.Now())) {
		return
	}
	if ctx.Err() != nil {
		return
	}
	w.reportMaintenance(w.compactOldDays(ctx))
}

// reportMaintenance reports err unless it is a shutdown cancellation, which is
// the expected result of Stop. It reports whether the pass should stop.
func (w *Writer) reportMaintenance(err error) (stop bool) {
	if err == nil {
		return false
	}
	if errors.Is(err, errStopping) {
		log.Printf("compaction: stopped early for shutdown")
		return true
	}
	w.report(err)
	return false
}

// startMaintenance launches a maintenance pass in its own goroutine. A tick
// that arrives while the previous pass is still running is dropped: a pass is
// idempotent, so queueing it would only repeat the same work later.
func (w *Writer) startMaintenance() {
	if !w.maintRunning.CompareAndSwap(false, true) {
		return
	}
	w.maintWG.Add(1)
	go func() {
		// Clear the running flag only after the pass has fully exited, so the
		// next tick cannot overlap the tail of this goroutine.
		defer w.maintRunning.Store(false)
		defer w.maintWG.Done()
		w.maintenance(w.ctx)
	}()
}

func (w *Writer) Start() {
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(w.flushInterval)
		defer ticker.Stop()
		maintTicker := time.NewTicker(maintenanceInterval)
		defer maintTicker.Stop()

		// Run once at startup too, so a long-stopped process catches up on
		// backlog instead of waiting a full maintenance interval.
		w.startMaintenance()

		for {
			select {
			case <-ticker.C:
				w.report(w.Flush())
			case <-maintTicker.C:
				w.startMaintenance()
			case <-w.stopCh:
				w.report(w.Flush())
				return
			}
		}
	}()
}

// Stop flushes remaining buffered records and shuts down the background
// flusher. It returns the error from that final flush, if any.
func (w *Writer) Stop() error {
	close(w.stopCh)
	// Cancel first so an in-flight maintenance pass returns at its next check
	// instead of making Stop wait for the whole backlog.
	w.cancel()
	<-w.done
	// Wait for maintenance before the final flush so no compaction is still
	// touching the directory when the last records are written.
	w.maintWG.Wait()
	// Flush once more: records requeued by a failed final flush are still
	// buffered, and the background goroutine has already exited.
	return w.Flush()
}
