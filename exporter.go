package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

const prometheusContentType = "text/plain; version=0.0.4; charset=utf-8"

type exporterServer struct {
	config    PrometheusExporterConfig
	server    *http.Server
	listener  net.Listener
	cache     *snapshotCache
	semaphore chan struct{}
	internal  *internalMetrics

	listening atomic.Bool
	inFlight  atomic.Int64
	lastErr   atomic.Pointer[exporterError]

	beforeWrite   atomic.Pointer[exporterBeforeWrite]
	onError       func(error)
	onOutputError func(error)
	failureOnce   sync.Once
}

type exporterError struct {
	message string
	at      time.Time
}

type exporterBeforeWrite struct {
	fn func()
}

func (e *exporterServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != e.config.Path {
		http.NotFound(w, r)
		e.recordRequest(exporter404)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		e.recordRequest(exporter405)
		return
	}

	select {
	case e.semaphore <- struct{}{}:
		defer func() { <-e.semaphore }()
	default:
		http.Error(w, "too many concurrent scrapes", http.StatusServiceUnavailable)
		e.recordRequest(exporter503)
		return
	}
	e.inFlight.Add(1)
	defer e.inFlight.Add(-1)
	if e.internal != nil {
		e.internal.addExporterInFlight(1)
		defer e.internal.addExporterInFlight(-1)
	}

	useGzip := acceptsGzip(r.Header)
	payload, release, err := e.cache.AcquirePayload(r.Context(), useGzip)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrSnapshotLimit) || errors.Is(err, ErrRetiredPayloadBusy) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), status)
		if status == http.StatusServiceUnavailable {
			e.recordRequest(exporter503)
		} else {
			e.recordRequest(exporter500)
		}
		return
	}
	defer release()

	w.Header().Set("Content-Type", prometheusContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.Header().Set("Vary", "Accept-Encoding")
	if useGzip {
		w.Header().Set("Content-Encoding", "gzip")
	}
	if r.Method == http.MethodHead {
		e.recordRequest(exporter200)
		return
	}
	if hook := e.beforeWrite.Load(); hook != nil && hook.fn != nil {
		hook.fn()
	}
	written, writeErr := w.Write(payload)
	if writeErr == nil && written != len(payload) {
		writeErr = io.ErrShortWrite
	}
	e.recordRequest(exporter200)
	if writeErr != nil {
		e.reportOutputError(writeErr)
	}
}

func (e *exporterServer) recordRequest(code exporterCode) {
	if e.internal != nil {
		e.internal.recordExporterRequest(code)
	}
}

func (e *exporterServer) reportOutputError(err error) {
	if err == nil || e.onOutputError == nil {
		return
	}
	defer func() { _ = recover() }()
	e.onOutputError(err)
}

func (e *exporterServer) URL() string {
	return "http://" + e.listener.Addr().String() + e.config.Path
}

func (e *exporterServer) setBeforeWrite(fn func()) {
	if fn == nil {
		e.beforeWrite.Store(nil)
		return
	}
	e.beforeWrite.Store(&exporterBeforeWrite{fn: fn})
}

func (e *exporterServer) rememberFailure(err error) bool {
	if err == nil {
		return false
	}
	recorded := false
	e.failureOnce.Do(func() {
		e.listening.Store(false)
		e.lastErr.Store(&exporterError{message: err.Error(), at: time.Now()})
		recorded = true
	})
	return recorded
}

func safeErrorHandler(handler func(error), err error) {
	if handler == nil || err == nil {
		return
	}
	defer func() { _ = recover() }()
	handler(err)
}

type exporterErrorDispatcher struct {
	handler func(error)
	wake    chan struct{}

	mu               sync.Mutex
	pendingLifecycle error
	lifecycleCount   uint64
	pendingSnapshot  error
	snapshotCount    uint64
	closing          bool
}

func newExporterErrorDispatcher(handler func(error)) *exporterErrorDispatcher {
	if handler == nil {
		return nil
	}
	dispatcher := &exporterErrorDispatcher{
		handler: handler,
		wake:    make(chan struct{}, 1),
	}
	go dispatcher.run()
	return dispatcher
}

func (d *exporterErrorDispatcher) run() {
	for {
		<-d.wake
		for {
			d.mu.Lock()
			var err error
			if d.lifecycleCount != 0 {
				err = d.pendingLifecycle
				d.lifecycleCount--
				if d.lifecycleCount == 0 {
					d.pendingLifecycle = nil
				}
			} else if d.snapshotCount != 0 {
				err = d.pendingSnapshot
				d.snapshotCount--
				if d.snapshotCount == 0 {
					d.pendingSnapshot = nil
				}
			} else if d.closing {
				d.handler = nil
				d.mu.Unlock()
				return
			}
			d.mu.Unlock()
			if err == nil {
				break
			}
			safeErrorHandler(d.handler, err)
		}
	}
}

func (d *exporterErrorDispatcher) Dispatch(err error) {
	d.DispatchSnapshot(err)
}

func (d *exporterErrorDispatcher) DispatchSnapshot(err error) {
	if d == nil || err == nil {
		return
	}
	d.mu.Lock()
	if !d.closing {
		d.enqueueSnapshot(err)
	}
	d.mu.Unlock()
	d.signal()
}

func (d *exporterErrorDispatcher) DispatchLifecycle(err error) {
	if d == nil || err == nil {
		return
	}
	d.mu.Lock()
	if !d.closing {
		d.enqueueLifecycle(err)
	}
	d.mu.Unlock()
	d.signal()
}

func (d *exporterErrorDispatcher) signal() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *exporterErrorDispatcher) enqueueSnapshot(err error) {
	if d.snapshotCount == 0 {
		d.pendingSnapshot = err
	}
	// A backlog keeps one representative error plus a fixed-width callback
	// count. At uint64 saturation, further operations coalesce into that final
	// representative count instead of growing memory.
	if d.snapshotCount != ^uint64(0) {
		d.snapshotCount++
	}
}

func (d *exporterErrorDispatcher) enqueueLifecycle(err error) {
	if d.lifecycleCount == 0 {
		d.pendingLifecycle = err
	}
	if d.lifecycleCount != ^uint64(0) {
		d.lifecycleCount++
	}
}

func (d *exporterErrorDispatcher) Stop() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.closing = true
	d.mu.Unlock()
	d.signal()
}

type exactExporterPathHandler struct {
	path     string
	next     http.Handler
	internal *internalMetrics
}

func (h exactExporterPathHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rawPath := r.RequestURI
	if rawPath == "" {
		rawPath = r.URL.RequestURI()
	}
	if query := strings.IndexByte(rawPath, '?'); query >= 0 {
		rawPath = rawPath[:query]
	}
	if rawPath != h.path {
		http.NotFound(w, r)
		if h.internal != nil {
			h.internal.recordExporterRequest(exporter404)
		}
		return
	}
	h.next.ServeHTTP(w, r)
}

func acceptsGzip(header http.Header) bool {
	values := header.Values("Accept-Encoding")
	var (
		explicit      bool
		explicitValue bool
		wildcard      bool
	)
	for _, item := range strings.Split(strings.Join(values, ","), ",") {
		parts := strings.Split(item, ";")
		encoding := strings.TrimSpace(parts[0])
		if encoding == "" {
			continue
		}
		quality := 1.0
		validQuality := true
		for _, parameter := range parts[1:] {
			key, raw, ok := strings.Cut(strings.TrimSpace(parameter), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 || parsed > 1 {
				validQuality = false
				quality = 0
				continue
			}
			quality = parsed
		}
		acceptable := validQuality && quality > 0
		if strings.EqualFold(encoding, "gzip") {
			explicit = true
			explicitValue = acceptable
			continue
		}
		if encoding == "*" {
			wildcard = acceptable
		}
	}
	if explicit {
		return explicitValue
	}
	return wildcard
}

func (m *managerImpl) startExporter() error {
	listener, err := net.Listen("tcp", m.exporterConfig.ListenAddress)
	if err != nil {
		wrapped := fmt.Errorf("start Prometheus exporter on %q: %w", m.exporterConfig.ListenAddress, err)
		m.lastExporterErr = &exporterError{message: wrapped.Error(), at: time.Now()}
		return wrapped
	}
	m.lastExporterErr = nil

	exporter := &exporterServer{
		config:        *m.exporterConfig,
		listener:      listener,
		cache:         m.snapshotCache,
		semaphore:     make(chan struct{}, m.exporterConfig.MaxConcurrentScrapes),
		internal:      m.internal,
		onError:       m.reportExporterLifecycleError,
		onOutputError: m.reportExporterOutputError,
	}
	mux := http.NewServeMux()
	mux.Handle("/", exporter)
	exporter.server = &http.Server{
		Handler:           exactExporterPathHandler{path: exporter.config.Path, next: mux, internal: m.internal},
		ReadHeaderTimeout: m.exporterConfig.ReadHeaderTimeout,
		WriteTimeout:      m.exporterConfig.WriteTimeout,
		IdleTimeout:       m.exporterConfig.IdleTimeout,
	}
	m.exporter = exporter
	exporter.listening.Store(true)
	m.wg.Add(1)
	go func() {
		err := exporter.server.Serve(listener)
		exporter.listening.Store(false)
		unexpected := err != nil && !errors.Is(err, http.ErrServerClosed)
		recorded := unexpected && exporter.rememberFailure(err)
		if unexpected {
			if m.config.Logger != nil {
				m.config.Logger.Error("Prometheus exporter stopped unexpectedly", zap.Error(err))
			}
			if recorded {
				exporter.onError(err)
			}
		}
		m.wg.Done()
	}()
	return nil
}

func (m *managerImpl) reportExporterSnapshotError(err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	m.exporterErrors.DispatchSnapshot(err)
}

func (m *managerImpl) reportExporterLifecycleError(err error) {
	if err != nil {
		m.exporterErrors.DispatchLifecycle(err)
	}
}

func (m *managerImpl) reportExporterOutputError(err error) {
	if err == nil {
		return
	}
	wrapped := fmt.Errorf("write Prometheus exporter response: %w", err)
	m.internal.recordMetricError(errorSnapshot)
	if m.config.Logger != nil {
		now := time.Now().UnixNano()
		last := m.internal.lastErrorLog[errorSnapshot].Load()
		if now-last >= int64(time.Minute) && m.internal.lastErrorLog[errorSnapshot].CompareAndSwap(last, now) {
			m.config.Logger.Warn("Prometheus exporter response write failed", zap.Error(wrapped))
		}
	}
	m.exporterErrors.DispatchSnapshot(wrapped)
}

func (m *managerImpl) exporterHealth() error {
	if m.exporterConfig == nil {
		return nil
	}
	m.lifecycleMu.Lock()
	exporter := m.exporter
	startupErr := m.lastExporterErr
	m.lifecycleMu.Unlock()
	if exporter == nil {
		if startupErr != nil {
			return fmt.Errorf("Prometheus exporter is not listening: %s", startupErr.message)
		}
		return fmt.Errorf("Prometheus exporter is not listening: not started")
	}
	if exporter.listening.Load() {
		return nil
	}
	if runtimeErr := exporter.lastErr.Load(); runtimeErr != nil {
		return fmt.Errorf("Prometheus exporter is not listening: %s", runtimeErr.message)
	}
	return fmt.Errorf("Prometheus exporter is not listening")
}

func (m *managerImpl) healthCheck() error {
	return m.exporterHealth()
}

func (m *managerImpl) status() map[string]interface{} {
	status := map[string]interface{}{
		"initialized":                true,
		"counters_available":         getGlobalCounters() != nil,
		"histograms_available":       getGlobalHistograms() != nil,
		"labeled_counters_available": getGlobalLabeledCounters() != nil,
	}
	m.addExporterStatus(status)
	if counters := getGlobalCounters(); counters != nil {
		status["total_connections"] = counters.Get("total_connections")
		status["heartbeat"] = counters.Get("monitor_heartbeat")
	}
	return status
}

func (m *managerImpl) addExporterStatus(status map[string]interface{}) {
	enabled := m.exporterConfig != nil
	status["exporter_enabled"] = enabled
	status["exporter_listening"] = false
	status["exporter_address"] = ""
	status["exporter_path"] = ""
	status["snapshot_cached"] = false
	status["snapshot_age"] = ""
	status["stored_series"] = int64(0)
	status["estimated_store_bytes"] = int64(0)
	status["last_exporter_error"] = ""
	status["last_exporter_error_time"] = ""
	if !enabled {
		return
	}

	m.lifecycleMu.Lock()
	exporter := m.exporter
	startupErr := m.lastExporterErr
	m.lifecycleMu.Unlock()
	status["exporter_path"] = m.exporterConfig.Path
	if m.snapshotCache != nil {
		if current := m.snapshotCache.current.Load(); current != nil {
			status["snapshot_cached"] = true
			status["snapshot_age"] = time.Since(current.CapturedAt).String()
		}
	}
	if m.limiter != nil {
		status["stored_series"] = m.limiter.series.Load()
		status["estimated_store_bytes"] = m.limiter.bytes.Load()
	}
	lastErr := startupErr
	if exporter != nil {
		status["exporter_listening"] = exporter.listening.Load()
		status["exporter_address"] = exporter.listener.Addr().String()
		if runtimeErr := exporter.lastErr.Load(); runtimeErr != nil {
			lastErr = runtimeErr
		}
	}
	if lastErr != nil {
		status["last_exporter_error"] = lastErr.message
		status["last_exporter_error_time"] = lastErr.at.Format(time.RFC3339Nano)
	}
}

func (m *managerImpl) stopExporter() {
	if exporter := m.exporter; exporter != nil {
		exporter.listening.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), exporter.config.ShutdownTimeout)
		shutdownErr := exporter.server.Shutdown(ctx)
		cancel()
		if shutdownErr != nil && m.config.Logger != nil {
			m.config.Logger.Warn("Prometheus exporter graceful shutdown failed", zap.Error(shutdownErr))
		}
		if shutdownErr != nil {
			exporter.onError(fmt.Errorf("shutdown Prometheus exporter: %w", shutdownErr))
		}
		if err := exporter.server.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			if m.config.Logger != nil {
				m.config.Logger.Warn("Prometheus exporter force close failed", zap.Error(err))
			}
			exporter.onError(fmt.Errorf("close Prometheus exporter: %w", err))
		}
		exporter.beforeWrite.Store(nil)
	}
	if m.aggregationConfig == nil && m.snapshotCache != nil {
		m.snapshotCache.Close()
	}
}
