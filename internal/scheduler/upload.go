package scheduler

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/queue"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/upload"
)

// UploadWorker uploads queued images to the server.
// Supports concurrent uploads (default: 2) with connection rate limiting.
// When a camera's backlog exceeds CatchupThreshold, dequeue prefers newest images first.
// Each camera has its own uploader with independent credentials.
type UploadWorker struct {
	queues     map[string]*queue.Queue  // Camera ID -> Queue
	queueOrder []string                 // Order for round-robin
	configs    map[string]CameraConfig  // Camera ID -> Config
	uploaders  map[string]upload.Client // Camera ID -> Uploader (per-camera credentials)
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.RWMutex
	logger     Logger

	// Concurrent upload configuration
	maxConcurrent      int // Max concurrent uploads (scheduling limit; default: 2)
	workerCount        int // Pool size reserved under poolMu (>= maxConcurrent when limit is lowered)
	workChan           chan uploadTask
	poolWG             sync.WaitGroup
	poolMu             sync.Mutex // Serializes initial pool setup and SetMaxConcurrent spawns
	catchupThreshold   int        // Queue size to trigger LIFO mode (default: 20)
	activeUploads      int        // Current number of active uploads
	connectionMutex    sync.Mutex // Ensures only one connection established at a time
	lastConnectionTime time.Time  // Track last connection for rate limiting

	// In-flight tracking to prevent duplicate uploads
	inFlight   map[string]bool // File paths currently being uploaded
	inFlightMu sync.Mutex      // Separate mutex for in-flight map

	// Fail2ban protection
	minUploadInterval  time.Duration // Minimum time between uploads (rate limit)
	authBackoff        time.Duration // Backoff after auth failure
	retryDelay         time.Duration // Delay before single retry
	connectionInterval time.Duration // Minimum time between new connections (default: 2s)
	noteError          func(fingerprint, message string)

	// Statistics
	uploadsTotal      int64
	uploadsSuccess    int64
	uploadsFailed     int64
	uploadsRetried    int64
	uploadsToday      int64     // Daily counter
	todayDate         time.Time // Track current day for reset
	authFailures      int64
	lastUploadTime    time.Time
	lastSuccessTime   time.Time
	lastFailureTime   time.Time
	lastFailureReason string

	// Per-camera failure tracking (for fail2ban awareness)
	cameraFailures map[string]*uploadFailureState

	fileReadFailures map[string]int // per-path read failures before DropQueuedImage
	fileReadFailMu   sync.Mutex

	connectionProbeInterval time.Duration
	probeCameraIndex        int
	lastProbeTime           time.Time
	lastProbeOK             bool
	lastProbeError          string

	// onAttempt feeds the bridge-lifetime silence monitor (cmd/bridge):
	// the monitor owns the silence baseline, so a worker rebuild or a
	// stalled coordinator cannot stop the no_attempts signal.
	onAttempt func(cameraID string)
}

// uploadFailureState tracks failures for a single camera
type uploadFailureState struct {
	consecutiveFailures int
	lastFailure         time.Time
	lastAuthFailure     time.Time
	backoffUntil        time.Time
	lastAttempt         time.Time // Zero if the camera has never made an upload attempt
	lastFailureClass    string    // Stable class of the last failure (host_key_mismatch, auth_failed, ...)
	lastFailureReason   string    // Truncated raw error; carries host-specific detail
}

// uploadTask represents a single upload job
type uploadTask struct {
	cameraID   string
	image      *queue.QueuedImage
	queue      *queue.Queue
	config     CameraConfig
	uploader   upload.Client
	remotePath string
	// failState is the per-camera state captured when the task was
	// scheduled. A config save replaces the state object under the same
	// ID; a late result from the old instance must record on its own
	// object, not repopulate the cleared replacement.
	failState *uploadFailureState
}

// UploadWorkerConfig configures the upload worker
// Note: Individual uploaders are set per-camera via AddQueue
type UploadWorkerConfig struct {
	MaxConcurrent           int                               // Maximum concurrent uploads (default: 2)
	CatchupThreshold        int                               // Queue size to trigger LIFO mode (default: 20)
	MinUploadInterval       time.Duration                     // Minimum time between uploads (default: 1 second)
	AuthBackoff             time.Duration                     // Backoff after auth failure (default: 60 seconds)
	RetryDelay              time.Duration                     // Delay before single retry (default: 5 seconds)
	ConnectionInterval      time.Duration                     // Minimum time between new connections (default: 2 seconds)
	ConnectionProbeInterval time.Duration                     // TestConnection interval when a camera queue is empty (0 = default 1h)
	NoteError               func(fingerprint, message string) // Optional: report failure fingerprints to the health reporter
	OnAttempt               func(cameraID string)             // Optional: each upload attempt, for the silence monitor
	Logger                  Logger
}

// NewUploadWorker creates a new upload worker
func NewUploadWorker(cfg UploadWorkerConfig) *UploadWorker {
	ctx, cancel := context.WithCancel(context.Background())

	// Apply defaults
	maxConcurrent := cfg.MaxConcurrent
	if maxConcurrent == 0 {
		maxConcurrent = 2 // Default: 2 concurrent uploads (conservative for slow networks)
	}

	catchupThreshold := cfg.CatchupThreshold
	if catchupThreshold == 0 {
		catchupThreshold = 20 // Default: LIFO mode when queue > 20
	}

	minInterval := cfg.MinUploadInterval
	if minInterval == 0 {
		minInterval = time.Second
	}

	authBackoff := cfg.AuthBackoff
	if authBackoff == 0 {
		authBackoff = 60 * time.Second // Long backoff for auth failures (fail2ban protection)
	}

	retryDelay := cfg.RetryDelay
	if retryDelay == 0 {
		retryDelay = 5 * time.Second
	}

	connectionInterval := cfg.ConnectionInterval
	if connectionInterval == 0 {
		connectionInterval = 2 * time.Second // Stagger connection establishment
	}

	probeInterval := cfg.ConnectionProbeInterval
	if probeInterval == 0 {
		probeInterval = time.Hour
	}

	logger := cfg.Logger
	if logger == nil {
		logger = &defaultLogger{}
	}

	return &UploadWorker{
		queues:                  make(map[string]*queue.Queue),
		queueOrder:              make([]string, 0),
		configs:                 make(map[string]CameraConfig),
		uploaders:               make(map[string]upload.Client),
		ctx:                     ctx,
		cancel:                  cancel,
		logger:                  logger,
		maxConcurrent:           maxConcurrent,
		catchupThreshold:        catchupThreshold,
		minUploadInterval:       minInterval,
		authBackoff:             authBackoff,
		retryDelay:              retryDelay,
		connectionInterval:      connectionInterval,
		noteError:               cfg.NoteError,
		onAttempt:               cfg.OnAttempt,
		connectionProbeInterval: probeInterval,
		todayDate:               time.Now().Truncate(24 * time.Hour),
		cameraFailures:          make(map[string]*uploadFailureState),
		fileReadFailures:        make(map[string]int),
		inFlight:                make(map[string]bool),
	}
}

// maxFileReadFailures is how many read errors on one queued file before it is dropped.
const maxFileReadFailures = 3

// maxConcurrentUploadsCap is the upper bound for concurrent upload workers (matches web UI and orchestrator).
const maxConcurrentUploadsCap = 10

// SetMaxConcurrent updates the scheduling limit and spawns more worker goroutines when the limit increases.
// Lowering the limit does not stop existing goroutines; they remain idle until the limit rises again.
// The target count is reserved under poolMu before any goroutine spawns, so
// concurrent raises cannot read the same count, stack overlapping
// complements, and push the pool above the cap (issue #243).
func (w *UploadWorker) SetMaxConcurrent(n int) {
	if n < 1 {
		n = 1
	}
	if n > maxConcurrentUploadsCap {
		n = maxConcurrentUploadsCap
	}

	w.mu.Lock()
	w.maxConcurrent = n
	w.mu.Unlock()

	w.poolMu.Lock()
	wc := w.workChan
	cnt := w.workerCount
	if wc != nil && n > cnt {
		// Reserve the target count now: a concurrent caller that wins the
		// lock next sees the reservation and takes only the difference, or
		// none. Worker IDs stay unique because each caller derives them
		// from the count it observed under the same lock hold.
		w.workerCount = n
	}
	target := w.workerCount
	w.poolMu.Unlock()

	if wc == nil || n <= cnt {
		return
	}

	additional := n - cnt
	for i := 0; i < additional; i++ {
		workerID := cnt + i
		w.poolWG.Add(1)
		go func(id int) {
			defer w.poolWG.Done()
			w.uploadWorkerRoutine(id, wc)
		}(workerID)
	}

	w.logger.Info("Upload worker concurrency increased",
		"max_concurrent", n,
		"workers_added", additional,
		"worker_count", target)
}

// SetUploader replaces the SFTP client for a camera (e.g. after global timeout defaults change).
func (w *UploadWorker) SetUploader(cameraID string, uploader upload.Client) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.uploaders[cameraID]; !ok {
		return
	}
	w.uploaders[cameraID] = uploader
}

// AddQueue adds a camera queue to the upload worker with its own uploader
func (w *UploadWorker) AddQueue(cameraID string, q *queue.Queue, config CameraConfig, uploader upload.Client) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.queues[cameraID] = q
	w.configs[cameraID] = config
	w.uploaders[cameraID] = uploader
	w.queueOrder = append(w.queueOrder, cameraID)
	w.cameraFailures[cameraID] = &uploadFailureState{}
}

// RemoveQueue removes a camera queue from the upload worker
func (w *UploadWorker) RemoveQueue(cameraID string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	delete(w.queues, cameraID)
	delete(w.configs, cameraID)
	delete(w.uploaders, cameraID)
	delete(w.cameraFailures, cameraID)

	// Remove from queueOrder
	for i, id := range w.queueOrder {
		if id == cameraID {
			w.queueOrder = append(w.queueOrder[:i], w.queueOrder[i+1:]...)
			break
		}
	}
}

// Start begins the upload loop
func (w *UploadWorker) Start() {
	go w.run()
}

// Stop stops the upload worker gracefully
func (w *UploadWorker) Stop() {
	w.cancel()
}

// GetStats returns upload statistics
func (w *UploadWorker) GetStats() UploadStats {
	w.mu.RLock()
	defer w.mu.RUnlock()

	var queuedTotal int
	for _, q := range w.queues {
		queuedTotal += q.GetImageCount()
	}

	uploadRate := float64(0)
	if !w.lastSuccessTime.IsZero() {
		elapsed := time.Since(w.lastSuccessTime)
		if elapsed > 0 && w.uploadsSuccess > 0 {
			// Simple rate: uploads per minute over last period
			uploadRate = float64(w.uploadsSuccess) / elapsed.Minutes()
		}
	}

	return UploadStats{
		UploadsTotal:       w.uploadsTotal,
		UploadsSuccess:     w.uploadsSuccess,
		UploadsFailed:      w.uploadsFailed,
		UploadsRetried:     w.uploadsRetried,
		UploadsToday:       w.uploadsToday,
		AuthFailures:       w.authFailures,
		QueuedImages:       queuedTotal,
		LastUploadTime:     w.lastUploadTime,
		LastSuccessTime:    w.lastSuccessTime,
		LastFailureTime:    w.lastFailureTime,
		LastFailureReason:  w.lastFailureReason,
		UploadRatePerMin:   uploadRate,
		PerCameraFailures:  w.copyFailureStats(),
		PerCameraUpload:    w.copyCameraStates(),
		CurrentlyUploading: w.activeUploads > 0,
		ActiveUploads:      w.activeUploads,
		LastProbeTime:      w.lastProbeTime,
		LastProbeOK:        w.lastProbeOK,
		LastProbeError:     w.lastProbeError,
	}
}

// copyFailureStats creates a copy of per-camera failure counts (caller must hold lock)
func (w *UploadWorker) copyFailureStats() map[string]int64 {
	copy := make(map[string]int64, len(w.cameraFailures))
	for id, state := range w.cameraFailures {
		copy[id] = int64(state.consecutiveFailures)
	}
	return copy
}

// truncateReason caps the per-camera failure reason shown in the console,
// same cap as the reporter's message truncation.
func truncateReason(s string) string {
	runes := []rune(s)
	if len(runes) <= 200 {
		return s
	}
	return string(runes[:200])
}

// CameraUploadState is the per-camera view of upload health. Times are zero
// when the event has not happened yet.
type CameraUploadState struct {
	LastAttempt       time.Time
	LastFailure       time.Time
	LastFailureClass  string
	LastFailureReason string
}

// snapshot copies the observable upload state (caller must hold lock)
func (st *uploadFailureState) snapshot() CameraUploadState {
	return CameraUploadState{
		LastAttempt:       st.lastAttempt,
		LastFailure:       st.lastFailure,
		LastFailureClass:  st.lastFailureClass,
		LastFailureReason: st.lastFailureReason,
	}
}

// GetCameraUploadState returns the upload state for one camera. Zero state
// when the camera is unknown or was removed.
func (w *UploadWorker) GetCameraUploadState(cameraID string) CameraUploadState {
	w.mu.RLock()
	defer w.mu.RUnlock()

	st := w.cameraFailures[cameraID]
	if st == nil {
		return CameraUploadState{}
	}
	return st.snapshot()
}

// copyCameraStates copies the per-camera upload state (caller must hold lock)
func (w *UploadWorker) copyCameraStates() map[string]CameraUploadState {
	copy := make(map[string]CameraUploadState, len(w.cameraFailures))
	for id, st := range w.cameraFailures {
		if st == nil {
			continue
		}
		copy[id] = st.snapshot()
	}
	return copy
}

// UploadStats provides upload statistics
type UploadStats struct {
	UploadsTotal       int64                        `json:"uploads_total"`
	UploadsSuccess     int64                        `json:"uploads_success"`
	UploadsFailed      int64                        `json:"uploads_failed"`
	UploadsRetried     int64                        `json:"uploads_retried"`
	UploadsToday       int64                        `json:"uploads_today"` // Successful uploads today (resets at midnight)
	AuthFailures       int64                        `json:"auth_failures"`
	QueuedImages       int                          `json:"queued_images"`
	LastUploadTime     time.Time                    `json:"last_upload_time"`
	LastSuccessTime    time.Time                    `json:"last_success_time"`
	LastFailureTime    time.Time                    `json:"last_failure_time"`
	LastFailureReason  string                       `json:"last_failure_reason"`
	UploadRatePerMin   float64                      `json:"upload_rate_per_min"`
	PerCameraFailures  map[string]int64             `json:"per_camera_failures"` // Track failures per camera
	PerCameraUpload    map[string]CameraUploadState `json:"per_camera_upload"`   // Per-camera attempt and failure state
	CurrentlyUploading bool                         `json:"currently_uploading"`
	ActiveUploads      int                          `json:"active_uploads"` // Number of concurrent uploads in progress
	LastProbeTime      time.Time                    `json:"last_probe_time,omitempty"`
	LastProbeOK        bool                         `json:"last_probe_ok"`
	LastProbeError     string                       `json:"last_probe_error,omitempty"`
}

func (w *UploadWorker) run() {
	// Panic recovery: if this goroutine panics, log and restart after delay
	defer func() {
		if r := recover(); r != nil {
			w.logger.Error("Upload worker panicked, will restart",
				"panic", r,
				"stack", string(debug.Stack()))

			// Wait before restarting to avoid tight panic loop
			time.Sleep(10 * time.Second)

			// Only restart if context is still active (not explicitly stopped)
			if w.ctx.Err() == nil {
				w.logger.Info("Restarting upload worker after panic")
				go w.run()
			}
		}
	}()

	w.mu.Lock()
	initialN := w.maxConcurrent
	w.mu.Unlock()
	if initialN < 1 {
		initialN = 1
	}
	if initialN > maxConcurrentUploadsCap {
		initialN = maxConcurrentUploadsCap
	}

	bufCap := initialN * 2
	if bufCap < 8 {
		bufCap = 8
	}

	w.poolMu.Lock()
	workChan := make(chan uploadTask, bufCap)
	w.workChan = workChan
	w.workerCount = initialN
	w.poolMu.Unlock()

	w.logger.Info("Upload worker started",
		"max_concurrent", initialN,
		"catchup_threshold", w.catchupThreshold)

	for i := 0; i < initialN; i++ {
		w.poolWG.Add(1)
		go func(workerID int) {
			defer w.poolWG.Done()
			w.uploadWorkerRoutine(workerID, workChan)
		}(i)
	}

	// Main coordinator loop
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	var probeTicker *time.Ticker
	var probeC <-chan time.Time
	if w.connectionProbeInterval > 0 {
		probeTicker = time.NewTicker(w.connectionProbeInterval)
		defer probeTicker.Stop()
		probeC = probeTicker.C
	}

	for {
		select {
		case <-w.ctx.Done():
			w.logger.Info("Upload worker stopping")
			close(workChan)
			w.poolWG.Wait()
			w.poolMu.Lock()
			w.workChan = nil
			w.poolMu.Unlock()
			w.logger.Info("Upload worker stopped")
			return

		case <-ticker.C:
			w.scheduleUploads(workChan)

		case <-probeC:
			w.probeConnections()
		}
	}
}

// probeConnections runs TestConnection for one camera whose queue is empty.
func (w *UploadWorker) probeConnections() {
	w.mu.RLock()
	if len(w.queueOrder) == 0 {
		w.mu.RUnlock()
		return
	}

	n := len(w.queueOrder)
	start := w.probeCameraIndex % n
	cameraID := ""
	uploader := upload.Client(nil)
	probeFailState := (*uploadFailureState)(nil)
	nextProbeIndex := -1
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		id := w.queueOrder[idx]
		q := w.queues[id]
		up := w.uploaders[id]
		failState := w.cameraFailures[id]
		if q == nil || up == nil || failState == nil {
			continue
		}
		if q.GetImageCount() > 0 {
			continue
		}
		if time.Now().Before(failState.backoffUntil) {
			continue
		}
		cameraID = id
		uploader = up
		// Captured now: the dial below can outrun a config save, and the
		// result belongs to the instance it probed.
		probeFailState = failState
		nextProbeIndex = (idx + 1) % n
		break
	}
	w.mu.RUnlock()

	if nextProbeIndex >= 0 {
		w.mu.Lock()
		w.probeCameraIndex = nextProbeIndex
		w.mu.Unlock()
	}

	if uploader == nil {
		return
	}

	w.connectionMutex.Lock()
	if !w.lastConnectionTime.IsZero() {
		elapsed := time.Since(w.lastConnectionTime)
		if elapsed < w.connectionInterval {
			time.Sleep(w.connectionInterval - elapsed)
		}
	}
	w.lastConnectionTime = time.Now()
	w.connectionMutex.Unlock()

	err := uploader.TestConnection()
	class := ""
	if err != nil {
		class = upload.ClassifyUploadError(err)
	}

	w.mu.Lock()
	hadFailedProbe := !w.lastProbeOK && !w.lastProbeTime.IsZero()
	w.lastProbeTime = time.Now()
	w.lastProbeOK = err == nil
	probeErr := ""
	if err != nil {
		probeErr = err.Error()
		w.lastProbeError = probeErr
		// The console reads per-camera state; the worker-global probe
		// fields above only remember the last camera probed. The state is
		// the captured instance, not a by-ID lookup.
		if probeFailState != nil {
			probeFailState.lastFailure = time.Now()
			probeFailState.lastFailureClass = class
			probeFailState.lastFailureReason = truncateReason(probeErr)
		}
	} else {
		w.lastProbeError = ""
	}
	logFail := err != nil
	logRecover := err == nil && hadFailedProbe
	w.mu.Unlock()

	if logFail {
		w.logger.Warn("Upload connectivity probe failed",
			"camera", cameraID,
			"error", probeErr)
		if w.noteError != nil {
			w.noteError(upload.UploadFingerprint(class), fmt.Sprintf("camera %s probe: %s", cameraID, err))
		}
		return
	}
	if logRecover {
		w.logger.Info("Upload connectivity probe recovered",
			"camera", cameraID)
	}
}

// uploadWorkerRoutine is a worker goroutine that processes upload tasks
func (w *UploadWorker) uploadWorkerRoutine(workerID int, workChan <-chan uploadTask) {
	for task := range workChan {
		// Increment active uploads counter
		w.mu.Lock()
		w.activeUploads++
		w.mu.Unlock()

		// Panic recovery: uploadWithRetry can panic (e.g. nil deref in SFTP).
		// Log and treat as failure; cleanup always runs.
		func() {
			defer func() {
				// Cleanup: must run even on panic
				w.inFlightMu.Lock()
				delete(w.inFlight, task.image.FilePath)
				w.inFlightMu.Unlock()
				w.mu.Lock()
				w.activeUploads--
				w.mu.Unlock()

				if r := recover(); r != nil {
					w.logger.Error("Upload panicked in worker (pre-upload or sync path)",
						"worker", workerID,
						"camera", task.cameraID,
						"panic", r,
						"stack", string(debug.Stack()))
				}
			}()

			success := w.uploadWithRetry(task.cameraID, task.failState, task.uploader, task.image, task.remotePath)

			if success {
				w.clearFileReadFailure(task.image.FilePath)
				if err := task.queue.MarkUploaded(task.image); err != nil {
					w.logger.Error("Failed to mark uploaded",
						"worker", workerID,
						"camera", task.cameraID,
						"error", err)
				}
				w.resetSuccess(task.failState)
			}
		}()
	}
}

// scheduleUploads coordinates which images to upload next
func (w *UploadWorker) scheduleUploads(workChan chan<- uploadTask) {
	w.pruneStaleFileReadFailures()

	w.mu.RLock()
	if len(w.queueOrder) == 0 {
		w.mu.RUnlock()
		return
	}

	// Check how many upload slots are available
	availableSlots := w.maxConcurrent - w.activeUploads
	if availableSlots <= 0 {
		w.mu.RUnlock()
		return
	}

	// Round-robin across cameras
	cameras := make([]string, len(w.queueOrder))
	copy(cameras, w.queueOrder)
	w.mu.RUnlock()

	tasksScheduled := 0
	for _, cameraID := range cameras {
		if tasksScheduled >= availableSlots {
			break
		}

		w.mu.RLock()
		q := w.queues[cameraID]
		config := w.configs[cameraID]
		uploader := w.uploaders[cameraID]
		failState := w.cameraFailures[cameraID]
		w.mu.RUnlock()

		// Skip if camera was removed (nil check for safety)
		if q == nil || failState == nil {
			continue
		}

		// Skip if camera is in backoff
		if time.Now().Before(failState.backoffUntil) {
			continue
		}

		// Skip if no uploader configured
		if uploader == nil {
			continue
		}

		queued := q.GetImageCount()
		cameraNewestFirst := queued > w.catchupThreshold
		if cameraNewestFirst {
			w.logger.Debug("Catch-up mode active (LIFO)",
				"camera", cameraID,
				"queued", queued,
				"threshold", w.catchupThreshold)
		}

		// Try to get an image from this camera's queue
		img, err := q.DequeueNext(cameraNewestFirst)
		if err == queue.ErrQueueEmpty {
			continue
		}
		if err != nil {
			w.logger.Error("Failed to dequeue",
				"camera", cameraID,
				"error", err)
			continue
		}

		// Check if this image is already being uploaded (prevent duplicate uploads)
		w.inFlightMu.Lock()
		if w.inFlight[img.FilePath] {
			w.inFlightMu.Unlock()
			continue // Already being processed, skip
		}
		// Mark as in-flight before sending to worker
		w.inFlight[img.FilePath] = true
		w.inFlightMu.Unlock()

		// Build remote path
		remotePath := w.buildRemotePath(config.RemotePath, cameraID, img.Timestamp)

		// Send task to workers
		select {
		case workChan <- uploadTask{
			cameraID:   cameraID,
			image:      img,
			queue:      q,
			config:     config,
			uploader:   uploader,
			remotePath: remotePath,
			failState:  failState,
		}:
			tasksScheduled++
		default:
			// Channel full, remove from in-flight and try again next tick
			w.inFlightMu.Lock()
			delete(w.inFlight, img.FilePath)
			w.inFlightMu.Unlock()
		}
	}
}

func (w *UploadWorker) uploadWithRetry(cameraID string, failState *uploadFailureState, uploader upload.Client, img *queue.QueuedImage, remotePath string) bool {
	w.mu.Lock()
	now := time.Now()
	w.uploadsTotal++
	w.lastUploadTime = now
	// Captured at schedule time: a config save may have replaced the state
	// under this ID, and this attempt belongs to the instance it started
	// from.
	if failState != nil {
		failState.lastAttempt = now
	}
	w.mu.Unlock()

	// The silence monitor keys off this; outside the lock, as the error
	// reports are. The monitor remembers the high-water mark, so a state
	// reset by a worker rebuild does not erase a recent attempt.
	if w.onAttempt != nil {
		w.onAttempt(cameraID)
	}

	// Connection rate limiting: only one new connection at a time
	// This prevents triggering fail2ban with multiple simultaneous logins
	w.connectionMutex.Lock()
	if !w.lastConnectionTime.IsZero() {
		elapsed := time.Since(w.lastConnectionTime)
		if elapsed < w.connectionInterval {
			time.Sleep(w.connectionInterval - elapsed)
		}
	}
	w.lastConnectionTime = time.Now()
	w.connectionMutex.Unlock()

	// Read image data first to determine size
	imageData, err := readImageFile(img.FilePath)
	if err != nil {
		w.logger.Error("Failed to read image file",
			"camera", cameraID,
			"path", img.FilePath,
			"error", err)
		w.handleReadFailure(cameraID, failState, img, err)
		return false
	}

	// Calculate timeout based on file size and concurrent uploads
	// Assume minimum 5 KB/s per upload when bandwidth is shared (conservative for 3 concurrent)
	// Add 90s overhead for connection establishment, retries, and network variability
	minBytesPerSecond := 5 * 1024 // 5 KB/s (conservative for shared bandwidth)
	baseTimeout := 90 * time.Second
	sizeBasedTimeout := time.Duration(len(imageData)/minBytesPerSecond) * time.Second
	maxUploadTime := baseTimeout + sizeBasedTimeout

	// Cap at reasonable maximum (15 minutes for very large files)
	if maxUploadTime > 15*time.Minute {
		maxUploadTime = 15 * time.Minute
	}

	// Ensure minimum timeout of 3 minutes (generous for slow/shared connections)
	if maxUploadTime < 3*time.Minute {
		maxUploadTime = 3 * time.Minute
	}

	uploadDeadline := time.After(maxUploadTime)

	w.logger.Debug("Upload timeout calculated",
		"camera", cameraID,
		"file_size_kb", len(imageData)/1024,
		"timeout", maxUploadTime)

	// Channel for upload result
	type uploadResult struct {
		success bool
		err     error
	}
	resultCh := make(chan uploadResult, 1)

	// Run upload in goroutine with timeout protection
	go func() {
		defer func() {
			if r := recover(); r != nil {
				w.logger.Error("Upload panicked in upload goroutine",
					"camera", cameraID,
					"path", remotePath,
					"panic", r,
					"stack", string(debug.Stack()))
				resultCh <- uploadResult{false, fmt.Errorf("panic: %v", r)}
			}
		}()

		// First attempt
		err := uploader.Upload(remotePath, imageData)
		if err == nil {
			w.logger.Debug("Upload successful",
				"camera", cameraID,
				"path", remotePath,
				"size", len(imageData))
			resultCh <- uploadResult{true, nil}
			return
		}

		// First attempt failed - analyze error
		w.logger.Warn("Upload failed, will retry once",
			"camera", cameraID,
			"error", err)

		// Check if auth error (fail2ban sensitive)
		if w.isAuthError(err) {
			resultCh <- uploadResult{false, err}
			return
		}

		// Wait before retry
		time.Sleep(w.retryDelay)

		// Second (and final) attempt
		w.mu.Lock()
		w.uploadsRetried++
		w.mu.Unlock()

		err = uploader.Upload(remotePath, imageData)
		if err == nil {
			w.logger.Info("Upload succeeded on retry",
				"camera", cameraID,
				"path", remotePath)
			resultCh <- uploadResult{true, nil}
			return
		}

		w.logger.Error("Upload failed after retry",
			"camera", cameraID,
			"error", err)
		resultCh <- uploadResult{false, err}
	}()

	// Wait for result or timeout
	select {
	case result := <-resultCh:
		if result.success {
			w.recordSuccess()
			return true
		}
		w.recordFailure(cameraID, failState, result.err)
		if w.isAuthError(result.err) {
			w.handleAuthFailure(cameraID, failState)
		}
		return false

	case <-uploadDeadline:
		upload.InterruptUpload(uploader)
		w.logger.Error("Upload exceeded maximum time",
			"camera", cameraID,
			"file_size_kb", len(imageData)/1024,
			"max_time", maxUploadTime)
		w.recordFailure(cameraID, failState, fmt.Errorf("upload timeout after %v: %w", maxUploadTime, upload.ErrUploadDeadline))
		return false
	}
}

func (w *UploadWorker) clearFileReadFailure(path string) {
	w.fileReadFailMu.Lock()
	delete(w.fileReadFailures, path)
	w.fileReadFailMu.Unlock()
}

// pruneStaleFileReadFailures drops map entries whose queue files no longer exist.
func (w *UploadWorker) pruneStaleFileReadFailures() {
	w.fileReadFailMu.Lock()
	defer w.fileReadFailMu.Unlock()
	for path := range w.fileReadFailures {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			delete(w.fileReadFailures, path)
		}
	}
}

// handleReadFailure records a read error and drops the queued file after maxFileReadFailures.
func (w *UploadWorker) handleReadFailure(cameraID string, failState *uploadFailureState, img *queue.QueuedImage, err error) {
	if os.IsNotExist(err) {
		w.clearFileReadFailure(img.FilePath)
		w.mu.RLock()
		q := w.queues[cameraID]
		w.mu.RUnlock()
		if q != nil {
			_ = q.DropQueuedImage(img)
		}
		return
	}

	w.fileReadFailMu.Lock()
	count := w.fileReadFailures[img.FilePath] + 1
	w.fileReadFailures[img.FilePath] = count
	w.fileReadFailMu.Unlock()

	w.mu.RLock()
	q := w.queues[cameraID]
	w.mu.RUnlock()

	if count >= maxFileReadFailures && q != nil {
		if dropErr := q.DropQueuedImage(img); dropErr != nil {
			w.logger.Error("Failed to drop unreadable queued image",
				"camera", cameraID,
				"path", img.FilePath,
				"error", dropErr)
		} else {
			w.clearFileReadFailure(img.FilePath)
		}
	}

	w.recordFailure(cameraID, failState, err)
}

func (w *UploadWorker) buildRemotePath(basePath, cameraID string, timestamp time.Time) string {
	if basePath == "" {
		basePath = cameraID
	}

	// Ensure path doesn't end with /
	basePath = strings.TrimSuffix(basePath, "/")

	// Use millisecond timestamp for filename
	filename := fmt.Sprintf("%d.jpg", timestamp.UnixMilli())

	return fmt.Sprintf("%s/%s", basePath, filename)
}

func (w *UploadWorker) isAuthError(err error) bool {
	return upload.IsAuthErrorMessage(err)
}

func (w *UploadWorker) handleAuthFailure(cameraID string, failState *uploadFailureState) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.authFailures++
	w.uploadsFailed++
	w.lastFailureTime = time.Now()

	// The backoff belongs to the instance that failed; a config save has
	// already cleared the replacement.
	if failState == nil {
		w.logger.Warn("Auth failure for removed camera, per-camera backoff skipped",
			"camera", cameraID)
		return
	}
	failState.lastAuthFailure = time.Now()
	failState.backoffUntil = time.Now().Add(w.authBackoff)
	failState.consecutiveFailures++

	w.logger.Warn("Auth failure - backing off to avoid fail2ban",
		"camera", cameraID,
		"backoff_until", failState.backoffUntil,
		"consecutive_failures", failState.consecutiveFailures)
}

func (w *UploadWorker) recordSuccess() {
	w.mu.Lock()
	defer w.mu.Unlock()

	now := time.Now()
	today := now.Truncate(24 * time.Hour)

	// Reset daily counter if it's a new day
	if today.After(w.todayDate) {
		w.uploadsToday = 0
		w.todayDate = today
		w.logger.Info("Daily upload counter reset", "date", today.Format("2006-01-02"))
	}

	w.uploadsSuccess++
	w.uploadsToday++
	w.lastSuccessTime = now
}

// resetSuccess clears the consecutive-failure count of the instance that
// succeeded. The state is the captured object, not a by-ID lookup: a
// success from a replaced instance must not clear the replacement's count.
func (w *UploadWorker) resetSuccess(failState *uploadFailureState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if failState != nil {
		failState.consecutiveFailures = 0
	}
}

func (w *UploadWorker) recordFailure(cameraID string, failState *uploadFailureState, err error) {
	class := upload.ClassifyUploadError(err)

	w.mu.Lock()

	w.uploadsFailed++
	w.lastFailureTime = time.Now()
	w.lastFailureReason = err.Error()

	// failState is the instance the operation started from, captured at
	// schedule time. A camera removed mid-upload still has its (now
	// orphaned) state; the worker-level counters count either way and the
	// report below still fires.
	if failState != nil {
		failState.lastFailure = time.Now()
		failState.lastFailureClass = class
		failState.lastFailureReason = truncateReason(err.Error())
		failState.consecutiveFailures++

		// Exponential backoff for repeated failures (but less aggressive than auth)
		if failState.consecutiveFailures > 3 {
			backoffDuration := time.Duration(failState.consecutiveFailures*5) * time.Second
			if backoffDuration > 30*time.Second {
				backoffDuration = 30 * time.Second
			}
			failState.backoffUntil = time.Now().Add(backoffDuration)
		}
	}
	w.mu.Unlock()

	// Report outside the lock: the callback takes its own locks and, in
	// production, is the health reporter.
	if w.noteError != nil {
		w.noteError(upload.UploadFingerprint(class), fmt.Sprintf("camera %s: %s", cameraID, err))
	}
}

// readImageFile reads image data from a file
func readImageFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
