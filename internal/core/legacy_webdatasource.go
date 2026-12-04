package liqmap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"

	dbplatform "multipleexchangeliquidationmap/internal/platform/db"
)

const (
	defaultWebDataSourceIntervalMin  = 60
	defaultWebDataSourceTimeoutSec   = 60
	defaultWebDataSourceInitLoginSec = 300
	defaultWebDataSourceInitTimeout  = (defaultWebDataSourceInitLoginSec + 15) * time.Second
	defaultWebDataSourceMaxAttempts  = 3
	webDataSourcePayloadDir          = "playload"
	webDataSourceRuntimePrefix       = "coinglass_profile_runtime_"
	webDataSourceStaleRuntimeAge     = 10 * time.Minute
)

type WebDataSourceManager struct {
	app *App
	mu  sync.Mutex

	running       bool
	currentAction string
	stepLogs      []WebDataSourceStepLog
	runStartedAt  time.Time
	stepStartedAt time.Time
}

type webDataSourceRunOptions struct {
	background bool
	source     string
	symbol     string
}

type webDataSourceLoginState struct {
	URL            string `json:"url"`
	OnCoinglass    bool   `json:"onCoinglass"`
	OnTarget       bool   `json:"onTarget"`
	LoginGate      bool   `json:"loginGate"`
	LoginButtons   int    `json:"loginButtons"`
	ChartRoots     int    `json:"chartRoots"`
	UnlockedCharts int    `json:"unlockedCharts"`
}

func (state webDataSourceLoginState) ready() bool {
	return state.OnTarget && !state.LoginGate && state.UnlockedCharts > 0
}

func (opts webDataSourceRunOptions) modeLabel() string {
	if opts.background {
		return "server-background"
	}
	return "visible"
}

type WebDataSourceSettings struct {
	Enabled            bool   `json:"enabled"`
	Symbol             string `json:"symbol"`
	IntervalMin        int    `json:"interval_min"`
	TimeoutSec         int    `json:"timeout_sec"`
	ChromePath         string `json:"chrome_path"`
	ProfileDir         string `json:"profile_dir"`
	LastError          string `json:"last_error,omitempty"`
	LastSuccessTS      int64  `json:"last_success_ts,omitempty"`
	LastRunStartedTS   int64  `json:"last_run_started_ts,omitempty"`
	LastRunFinishedTS  int64  `json:"last_run_finished_ts,omitempty"`
	LastRunStatus      string `json:"last_run_status,omitempty"`
	LastRunRecordCount int    `json:"last_run_record_count,omitempty"`
}

type WebDataSourceRunRow struct {
	ID           int64  `json:"id"`
	StartedAt    int64  `json:"started_at"`
	FinishedAt   int64  `json:"finished_at"`
	Status       string `json:"status"`
	WindowDays   int    `json:"window_days"`
	ErrorMessage string `json:"error_message,omitempty"`
	RecordsCount int    `json:"records_count"`
}

type WebDataSourceStatus struct {
	Enabled       bool                   `json:"enabled"`
	Running       bool                   `json:"running"`
	Symbol        string                 `json:"symbol"`
	IntervalMin   int                    `json:"interval_min"`
	TimeoutSec    int                    `json:"timeout_sec"`
	ChromePath    string                 `json:"chrome_path"`
	ProfileDir    string                 `json:"profile_dir"`
	LastError     string                 `json:"last_error,omitempty"`
	LastSuccessTS int64                  `json:"last_success_ts,omitempty"`
	NextRunTS     int64                  `json:"next_run_ts,omitempty"`
	CurrentAction string                 `json:"current_action,omitempty"`
	StepLogs      []WebDataSourceStepLog `json:"step_logs,omitempty"`
	LastRun       *WebDataSourceRunRow   `json:"last_run,omitempty"`
	RecentRuns    []WebDataSourceRunRow  `json:"recent_runs,omitempty"`
}

type WebDataSourceStepLog struct {
	TS     int64  `json:"ts"`
	Step   string `json:"step"`
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
}

type WebDataSourcePoint struct {
	Exchange string  `json:"exchange"`
	Side     string  `json:"side"`
	Leverage string  `json:"leverage"`
	Price    float64 `json:"price"`
	LiqValue float64 `json:"liq_value"`
}

type WebDataSourceTopPoint struct {
	Side     string  `json:"side"`
	Price    float64 `json:"price"`
	LiqValue float64 `json:"liq_value"`
}

type WebDataSourceAxisTick struct {
	Value float64 `json:"value"`
	Label string  `json:"label"`
}

type WebDataSourceAxisScale struct {
	Min      float64                 `json:"min"`
	Max      float64                 `json:"max"`
	MinLabel string                  `json:"min_label"`
	MaxLabel string                  `json:"max_label"`
	Interval float64                 `json:"interval,omitempty"`
	Ticks    []WebDataSourceAxisTick `json:"ticks"`
}

type WebDataSourceChartAxes struct {
	Left  *WebDataSourceAxisScale `json:"left"`
	Right *WebDataSourceAxisScale `json:"right"`
}

type WebDataSourceSnapshotMeta struct {
	ID         int64   `json:"id"`
	Symbol     string  `json:"symbol"`
	WindowDays int     `json:"window_days"`
	CapturedAt int64   `json:"captured_at"`
	RangeLow   float64 `json:"range_low"`
	RangeHigh  float64 `json:"range_high"`
}

type WebDataSourceMapResponse struct {
	HasData       bool                       `json:"has_data"`
	Window        string                     `json:"window"`
	Symbol        string                     `json:"symbol"`
	StackBy       string                     `json:"stack_by,omitempty"`
	GeneratedAt   int64                      `json:"generated_at"`
	CurrentPrice  float64                    `json:"current_price"`
	RangeLow      float64                    `json:"range_low"`
	RangeHigh     float64                    `json:"range_high"`
	TopLongPrice  float64                    `json:"top_long_price"`
	TopLongValue  float64                    `json:"top_long_value"`
	TopShortPrice float64                    `json:"top_short_price"`
	TopShortValue float64                    `json:"top_short_value"`
	TopLongs      []WebDataSourceTopPoint    `json:"top_longs"`
	TopShorts     []WebDataSourceTopPoint    `json:"top_shorts"`
	LongTotal     float64                    `json:"long_total"`
	ShortTotal    float64                    `json:"short_total"`
	LeftAxis      *WebDataSourceAxisScale    `json:"left_axis,omitempty"`
	RightAxis     *WebDataSourceAxisScale    `json:"right_axis,omitempty"`
	ByExchange    []ExchangeContribution     `json:"by_exchange"`
	Points        []WebDataSourcePoint       `json:"points"`
	LastError     string                     `json:"last_error,omitempty"`
	Snapshot      *WebDataSourceSnapshotMeta `json:"snapshot,omitempty"`
}

type capturedPayloadMeta struct {
	RangeLow  float64 `json:"range_low"`
	RangeHigh float64 `json:"range_high"`
	HookHits  int     `json:"hook_hits"`
	Source    string  `json:"source,omitempty"`
}

type webDataSourceSession struct {
	taskCtx   context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	cleanup   func()
}

type webDataSourceProgress struct {
	action    string
	startedAt time.Time
	stepSince time.Time
	manager   *WebDataSourceManager
}

type webMouseTarget struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Text  string  `json:"text"`
	Value string  `json:"value"`
}

func newWebDataSourceManager(app *App) *WebDataSourceManager {
	m := &WebDataSourceManager{app: app}
	m.cleanupStaleRunningRuns("run interrupted before completion")
	m.cleanupStaleRuntimeProfiles()
	return m
}

func (m *WebDataSourceManager) start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cfg := m.loadSettings()
				if !cfg.Enabled {
					continue
				}
				if !m.shouldAutoRun(cfg, time.Now()) {
					continue
				}
				_, _ = m.triggerRun(ctx, nil)
			}
		}
	}()
}

func (m *WebDataSourceManager) saveCapturedPayload(symbol string, windowDays, attempt int, payload map[string]any, meta capturedPayloadMeta) error {
	if len(payload) == 0 {
		return nil
	}
	if err := os.MkdirAll(webDataSourcePayloadDir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	source := strings.TrimSpace(strings.ToLower(meta.Source))
	if source == "" {
		source = "unknown"
	}
	name := fmt.Sprintf("%s_%s_%dd_attempt%d_%s_payload.json", time.Now().Format("20060102_150405"), strings.ToLower(normalizeWebDataSourceSymbol(symbol)), windowDays, attempt, source)
	return os.WriteFile(filepath.Join(webDataSourcePayloadDir, name), raw, 0o644)
}

func (m *WebDataSourceManager) shouldAutoRun(cfg WebDataSourceSettings, now time.Time) bool {
	m.mu.Lock()
	running := m.running
	m.mu.Unlock()
	if running {
		return false
	}

	lastTS := cfg.LastRunFinishedTS
	if cfg.LastSuccessTS > lastTS {
		lastTS = cfg.LastSuccessTS
	}
	captureTS := latestScheduledWebDataSourceCaptureTSForInterval(now, cfg.IntervalMin)
	return now.UnixMilli() >= captureTS && lastTS < captureTS
}

func (m *WebDataSourceManager) nextAutoRunTS(cfg WebDataSourceSettings, now time.Time) int64 {
	return nextScheduledWebDataSourceCaptureTSForInterval(now, cfg.IntervalMin)
}

func (m *WebDataSourceManager) triggerRun(parent context.Context, windowDays *int) (bool, error) {
	if err := m.beginRun(); err != nil {
		return false, err
	}
	go func() {
		defer m.endRun()
		if err := m.runAfterStart(parent, windowDays); err != nil {
			log.Printf("webdatasource run failed: %v", err)
		}
	}()
	return true, nil
}

func (m *WebDataSourceManager) runSync(parent context.Context, windowDays *int) error {
	if err := m.beginRun(); err != nil {
		return err
	}
	defer m.endRun()
	return m.runAfterStart(parent, windowDays)
}

func (m *WebDataSourceManager) runTelegramCommand(parent context.Context, windowDays *int) error {
	return m.runAfterStartWithOptions(parent, windowDays, webDataSourceRunOptions{
		background: true,
		source:     "telegram-command",
		symbol:     "ETH",
	})
}

func (m *WebDataSourceManager) beginRun() error {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return errors.New("webdatasource run already in progress")
	}
	m.cleanupStaleRunningRuns("run interrupted before completion")
	m.running = true
	m.mu.Unlock()
	return nil
}

func (m *WebDataSourceManager) endRun() {
	m.mu.Lock()
	m.running = false
	m.mu.Unlock()
}

func (m *WebDataSourceManager) runAfterStart(parent context.Context, windowDays *int) error {
	return m.runAfterStartWithOptions(parent, windowDays, webDataSourceRunOptions{})
}

func (m *WebDataSourceManager) runAfterStartWithOptions(parent context.Context, windowDays *int, opts webDataSourceRunOptions) error {
	cfg := m.loadSettings()
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = defaultWebDataSourceTimeoutSec * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return m.runOnce(ctx, windowDays, opts)
}

func (m *WebDataSourceManager) triggerInit(parent context.Context) (bool, error) {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return false, errors.New("webdatasource run already in progress")
	}
	m.cleanupStaleRunningRuns("run interrupted before completion")
	m.running = true
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			m.running = false
			m.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(parent, defaultWebDataSourceInitTimeout)
		defer cancel()
		if err := m.runInitSession(ctx); err != nil {
			log.Printf("webdatasource init failed: %v", err)
		}
	}()
	return true, nil
}

func (m *WebDataSourceManager) finishRunState(status, errMsg string, records int) {
	now := time.Now().UnixMilli()
	_ = m.setSetting("last_run_finished_ts", strconv.FormatInt(now, 10))
	_ = m.setSetting("last_run_status", status)
	_ = m.setSetting("last_run_record_count", strconv.Itoa(records))
	if errMsg != "" {
		_ = m.setSetting("last_error", errMsg)
		return
	}
	_ = m.setSetting("last_error", "")
	_ = m.setSetting("last_success_ts", strconv.FormatInt(now, 10))
}

func (m *WebDataSourceManager) insertRun(windowDays int, status, errMsg string, records int) (int64, error) {
	now := time.Now().UnixMilli()
	id, err := m.app.db.InsertID(`INSERT INTO webdatasource_runs(started_at, finished_at, status, window_days, error_message, records_count, source_meta_json) VALUES(?, ?, ?, ?, ?, ?, '')`,
		now, 0, status, windowDays, errMsg, records)
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (m *WebDataSourceManager) updateRun(id int64, status, errMsg string, records int) error {
	now := time.Now().UnixMilli()
	_, err := dbplatform.ExecWithBusyRetry(m.app.db, `UPDATE webdatasource_runs SET finished_at=?, status=?, error_message=?, records_count=? WHERE id=?`,
		now, status, errMsg, records, id)
	return err
}

func (m *WebDataSourceManager) insertSnapshot(symbol string, windowDays int, rangeLow, rangeHigh float64, payload map[string]any) (int64, error) {
	now := time.Now().UnixMilli()
	raw, _ := json.Marshal(payload)
	id, err := m.app.db.InsertID(`INSERT INTO webdatasource_snapshots(symbol, window_days, captured_at, range_low, range_high, payload_json) VALUES(?, ?, ?, ?, ?, ?)`,
		normalizeWebDataSourceSymbol(symbol), windowDays, now, rangeLow, rangeHigh, string(raw))
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (m *WebDataSourceManager) insertPoints(symbol string, snapshotID int64, windowDays int, points []WebDataSourcePoint) error {
	symbol = normalizeWebDataSourceSymbol(symbol)
	return dbplatform.WithBusyRetry(func() error {
		tx, err := m.app.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stmt, err := tx.Prepare(`INSERT INTO webdatasource_points(snapshot_id, symbol, window_days, side, exchange, leverage, price, liq_value, captured_at) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		now := time.Now().UnixMilli()
		for _, pt := range points {
			if _, err := stmt.Exec(snapshotID, symbol, windowDays, pt.Side, pt.Exchange, pt.Leverage, pt.Price, pt.LiqValue, now); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

func (m *WebDataSourceManager) runOnce(ctx context.Context, windowDays *int, opts webDataSourceRunOptions) error {
	started := time.Now().UnixMilli()
	_ = m.setSetting("last_run_started_ts", strconv.FormatInt(started, 10))
	_ = m.setSetting("last_run_status", "running")
	_ = m.setSetting("last_error", "")
	m.resetStepLogs()

	windows := []int{1, 7, 30}
	if windowDays != nil && (*windowDays == 1 || *windowDays == 7 || *windowDays == 30) {
		windows = []int{*windowDays}
	}
	cfg := m.loadSettings()
	symbol := normalizeWebDataSourceSymbol(opts.symbol)
	if strings.TrimSpace(opts.symbol) == "" {
		symbol = normalizeWebDataSourceSymbol(cfg.Symbol)
	}
	opts.symbol = symbol
	chromePath := strings.TrimSpace(cfg.ChromePath)
	if chromePath == "" {
		chromePath = detectChromePath()
	}
	if chromePath == "" {
		err := errors.New("chrome/chromium executable not found")
		m.appendStepLog("Detect Chrome", "failed", err.Error())
		m.finishRunState("failed", err.Error(), 0)
		return err
	}

	progress := &webDataSourceProgress{
		action:    "Start web datasource capture",
		startedAt: time.Now(),
		stepSince: time.Now(),
		manager:   m,
	}
	m.syncProgressClock(progress.startedAt, progress.stepSince, progress.action)
	source := strings.TrimSpace(opts.source)
	if source == "" {
		source = "webdatasource"
	}
	m.appendStepLog("Start capture task", "info", fmt.Sprintf("symbol=%s | windows=%v | mode=%s | source=%s", symbol, windows, opts.modeLabel(), source))
	stopProgressLogger := m.startProgressLogger(ctx, progress)
	defer stopProgressLogger()

	captureProfileDir, cleanupProfile, err := m.prepareCaptureProfile(ctx, cfg.ProfileDir)
	if err != nil {
		m.appendStepLog("Prepare Runtime Profile", "failed", err.Error())
		m.finishRunState("failed", err.Error(), 0)
		return err
	}
	defer cleanupProfile()
	m.appendStepLog("Prepare Runtime Profile", "success", fmt.Sprintf("source=%s | runtime=%s", cfg.ProfileDir, captureProfileDir))

	progress.setAction("Launch Chrome and open Coinglass")
	session, err := m.newCaptureSessionV4(ctx, chromePath, captureProfileDir, progress, opts)
	if err != nil {
		m.appendStepLog("Init Coinglass capture session", "failed", err.Error())
		m.finishRunState("failed", err.Error(), 0)
		return err
	}
	defer session.close()

	totalRecords := 0
	for _, days := range windows {
		runID, err := m.insertRun(days, "running", "", 0)
		if err != nil {
			continue
		}
		var recordsThisRun int
		var meta capturedPayloadMeta
		var attemptErr error
		for attempt := 1; attempt <= defaultWebDataSourceMaxAttempts; attempt++ {
			progress.setAction(fmt.Sprintf("Switch and capture %d day window (attempt %d/%d)", days, attempt, defaultWebDataSourceMaxAttempts))
			m.appendStepLog("Prepare capture window", "info", fmt.Sprintf("%d day | attempt %d/%d", days, attempt, defaultWebDataSourceMaxAttempts))
			payload, currentMeta, err := m.captureWindowV2(session, progress, days)
			if err == nil {
				points, rangeLow, rangeHigh := normalizeWebDataSourcePayload(payload)
				if rangeLow == 0 && currentMeta.RangeLow != 0 {
					rangeLow = currentMeta.RangeLow
				}
				if rangeHigh == 0 && currentMeta.RangeHigh != 0 {
					rangeHigh = currentMeta.RangeHigh
				}
				if len(points) == 0 {
					err = errors.New("coinglass payload parsed 0 points")
				} else if rangeErr := validateWebDataSourcePayloadRange(symbol, rangeLow, rangeHigh); rangeErr != nil {
					err = rangeErr
				} else {
					payload["symbol"] = symbol
					snapshotID, snapErr := m.insertSnapshot(symbol, days, rangeLow, rangeHigh, payload)
					if snapErr != nil {
						err = snapErr
					} else if pointErr := m.insertPoints(symbol, snapshotID, days, points); pointErr != nil {
						err = pointErr
					} else if payloadErr := m.saveCapturedPayload(symbol, days, attempt, payload, currentMeta); payloadErr != nil {
						err = payloadErr
					} else {
						meta = currentMeta
						recordsThisRun = len(points)
						totalRecords += len(points)
						metaJSON, _ := json.Marshal(meta)
						_, _ = dbplatform.ExecWithBusyRetry(m.app.db, `UPDATE webdatasource_runs SET source_meta_json=? WHERE id=?`, string(metaJSON), runID)
						_ = m.updateRun(runID, "success", "", len(points))
						m.appendStepLog("Save capture result", "success", fmt.Sprintf("%d day | %d points | attempt %d/%d", days, len(points), attempt, defaultWebDataSourceMaxAttempts))
						attemptErr = nil
						break
					}
				}
			}
			attemptErr = err
			m.appendStepLog("Capture window failed", "failed", fmt.Sprintf("%d day | attempt %d/%d | %s", days, attempt, defaultWebDataSourceMaxAttempts, err.Error()))
			if attempt < defaultWebDataSourceMaxAttempts {
				m.appendStepLog("Retry capture window", "info", fmt.Sprintf("%d day | wait 2s before retry", days))
				if sleepErr := sleepWithContext(ctx, 2*time.Second); sleepErr != nil {
					attemptErr = sleepErr
					break
				}
			}
		}
		if attemptErr != nil {
			_ = m.updateRun(runID, "failed", attemptErr.Error(), recordsThisRun)
			m.finishRunState("failed", attemptErr.Error(), 0)
			return attemptErr
		}
	}
	progress.setAction("Capture completed")
	m.appendStepLog("Capture finished", "success", fmt.Sprintf("records=%d", totalRecords))
	m.finishRunState("success", "", totalRecords)
	if symbol == "ETH" {
		m.triggerAnalysisBacktestAfterWebDataSourceCapture()
		m.triggerTelegramAfterWebDataSourceCapture()
	}
	return nil
}

func (m *WebDataSourceManager) triggerAnalysisBacktestAfterWebDataSourceCapture() {
	snapshot, err := m.app.BuildAnalysisSnapshot()
	if err != nil {
		if m.app.debug {
			log.Printf("analysis snapshot after webdatasource capture failed: %v", err)
		}
		return
	}
	if err := m.app.recordAnalysisDirectionSignal(snapshot); err != nil {
		if m.app.debug {
			log.Printf("record analysis direction signal after webdatasource capture failed: %v", err)
		}
	}
}

func (m *WebDataSourceManager) triggerTelegramAfterWebDataSourceCapture() {
	settings := m.app.loadSettings()
	if !settings.NotifyEnabled {
		return
	}
	if !m.app.beginTelegramBundleSend() {
		if m.app.debug {
			log.Printf("skip immediate telegram send after webdatasource capture: bundle already running")
		}
		return
	}
	go func() {
		defer m.app.endTelegramBundleSend()
		if err := m.app.sendTelegramThirtyDayBundleLocked(false); err != nil {
			if m.app.debug {
				log.Printf("immediate telegram send after webdatasource capture failed: %v", err)
			}
			return
		}
		m.app.setLastNotifyTS(time.Now().UnixMilli())
	}()
}

func (m *WebDataSourceManager) runInitSession(ctx context.Context) error {
	started := time.Now().UnixMilli()
	_ = m.setSetting("last_run_started_ts", strconv.FormatInt(started, 10))
	_ = m.setSetting("last_run_status", "running")
	_ = m.setSetting("last_error", "")
	m.resetStepLogs()

	cfg := m.loadSettings()
	chromePath := strings.TrimSpace(cfg.ChromePath)
	if chromePath == "" {
		chromePath = detectChromePath()
	}
	if chromePath == "" {
		err := errors.New("chrome/chromium executable not found")
		m.appendStepLog("Detect Chrome", "failed", err.Error())
		m.finishRunState("failed", err.Error(), 0)
		return err
	}
	if err := os.MkdirAll(cfg.ProfileDir, 0o755); err != nil {
		m.appendStepLog("Prepare Profile Dir", "failed", err.Error())
		m.finishRunState("failed", err.Error(), 0)
		return err
	}

	progress := &webDataSourceProgress{
		action:    "Initialize Coinglass session",
		startedAt: time.Now(),
		stepSince: time.Now(),
		manager:   m,
	}
	m.syncProgressClock(progress.startedAt, progress.stepSince, progress.action)
	m.appendStepLog("Start Init Session", "info", "Open Coinglass and keep local profile")
	stopProgressLogger := m.startProgressLogger(ctx, progress)
	defer stopProgressLogger()

	opts := webDataSourceChromeOptions(chromePath, cfg.ProfileDir, false)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	taskCtx, cancelTask := chromedp.NewContext(allocCtx)
	session := &webDataSourceSession{
		taskCtx: taskCtx,
		cancel: func() {
			cancelTask()
			cancelAlloc()
		},
	}
	defer session.close()

	if err := m.runLoggedStep(session.taskCtx, progress, "Open Coinglass Login Page", func() (string, error) {
		err := chromedp.Run(session.taskCtx, chromedp.ActionFunc(func(ctx context.Context) error {
			_, _, _, err := page.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap").Do(ctx)
			return err
		}))
		if err != nil {
			return "", err
		}
		return "Chrome opened, please complete login in the page", nil
	}); err != nil {
		m.finishRunState("failed", err.Error(), 0)
		return err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "Wait For Manual Login", func() (string, error) {
		m.appendStepLog("Login Tip", "info", fmt.Sprintf("Please finish Coinglass login within %d seconds; success is reported only after the Binance charts unlock", defaultWebDataSourceInitLoginSec))
		deadline := time.Now().Add(time.Duration(defaultWebDataSourceInitLoginSec) * time.Second)
		if ctxDeadline, ok := session.taskCtx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		lastState := webDataSourceLoginState{}
		for {
			remaining := int(time.Until(deadline).Seconds())
			if remaining < 0 {
				remaining = 0
			}
			progress.setAction(fmt.Sprintf("Login to Coinglass in Chrome, %d seconds remaining", remaining))
			if time.Now().After(deadline) {
				return "", fmt.Errorf("coinglass login was not completed: url=%q loginGate=%t loginButtons=%d chartRoots=%d unlockedCharts=%d", lastState.URL, lastState.LoginGate, lastState.LoginButtons, lastState.ChartRoots, lastState.UnlockedCharts)
			}

			var state webDataSourceLoginState
			if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceInspectLoginJS(), &state)); err == nil {
				lastState = state
				if state.ready() {
					if err := sleepWithContext(session.taskCtx, 2*time.Second); err != nil {
						return "", err
					}
					return fmt.Sprintf("verified url=%q chartRoots=%d unlockedCharts=%d", state.URL, state.ChartRoots, state.UnlockedCharts), nil
				}
				if state.OnCoinglass && !state.OnTarget && !state.LoginGate && state.LoginButtons == 0 {
					if err := chromedp.Run(session.taskCtx, chromedp.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap")); err != nil && m.app.debug {
						log.Printf("navigate to Coinglass liquidation map after login failed: %v", err)
					}
				}
			}
			sleepStep := 5 * time.Second
			if time.Until(deadline) < sleepStep {
				sleepStep = time.Until(deadline)
			}
			if sleepStep <= 0 {
				return "", fmt.Errorf("coinglass login was not completed: url=%q loginGate=%t loginButtons=%d chartRoots=%d unlockedCharts=%d", lastState.URL, lastState.LoginGate, lastState.LoginButtons, lastState.ChartRoots, lastState.UnlockedCharts)
			}
			if err := sleepWithContext(session.taskCtx, sleepStep); err != nil {
				return "", err
			}
		}
	}); err != nil {
		m.appendStepLog("Init Session Completed", "failed", err.Error())
		m.finishRunState("failed", err.Error(), 0)
		return err
	}

	progress.setAction("Init Session Completed")
	m.appendStepLog("Init Session Completed", "success", "Coinglass login and unlocked Binance charts verified; session saved to the configured Profile directory")
	m.finishRunState("success", "", 0)
	return nil
}

func (p *webDataSourceProgress) setAction(action string) {
	p.action = action
	p.stepSince = time.Now()
	if p.manager != nil {
		p.manager.setCurrentAction(action)
	}
}

func (m *WebDataSourceManager) setCurrentAction(action string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.currentAction = strings.TrimSpace(action)
	if m.currentAction != "" {
		m.stepStartedAt = time.Now()
	}
}

func (m *WebDataSourceManager) syncProgressClock(startedAt, stepStartedAt time.Time, action string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runStartedAt = startedAt
	m.stepStartedAt = stepStartedAt
	m.currentAction = strings.TrimSpace(action)
}

func (m *WebDataSourceManager) resetStepLogs() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.currentAction = ""
	m.stepLogs = nil
	m.runStartedAt = time.Time{}
	m.stepStartedAt = time.Time{}
}

func (m *WebDataSourceManager) appendStepLog(step, result, detail string) {
	entry := WebDataSourceStepLog{
		TS:     time.Now().UnixMilli(),
		Step:   strings.TrimSpace(step),
		Result: strings.TrimSpace(result),
		Detail: strings.TrimSpace(detail),
	}
	m.mu.Lock()
	m.stepLogs = append(m.stepLogs, entry)
	if len(m.stepLogs) > 240 {
		m.stepLogs = append([]WebDataSourceStepLog(nil), m.stepLogs[len(m.stepLogs)-240:]...)
	}
	runStartedAt := m.runStartedAt
	stepStartedAt := m.stepStartedAt
	m.mu.Unlock()
	totalSec := 0
	if !runStartedAt.IsZero() {
		totalSec = int(time.Since(runStartedAt).Seconds())
	}
	stepSec := 0
	if !stepStartedAt.IsZero() {
		stepSec = int(time.Since(stepStartedAt).Seconds())
	}
	message := strings.TrimSpace(entry.Step)
	if strings.TrimSpace(entry.Detail) != "" {
		message += " | " + strings.TrimSpace(entry.Detail)
	}
	if message == "" {
		message = "-"
	}
	log.Printf("webdatasource progress: t+%ds | step+%ds | %s | %s",
		totalSec,
		stepSec,
		compactConsoleLogText(message, 140),
		compactConsoleLogText(entry.Result, 24),
	)
}

func compactConsoleLogText(s string, max int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "-"
	}
	s = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

func (m *WebDataSourceManager) snapshotStepLogs() (string, []WebDataSourceStepLog) {
	m.mu.Lock()
	defer m.mu.Unlock()
	logs := append([]WebDataSourceStepLog(nil), m.stepLogs...)
	return m.currentAction, logs
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func webDataSourceInspectLoginJS() string {
	return `(() => {
		const bodyText = String(document.body ? document.body.innerText : '');
		const normalize = value => String(value || '').replace(/\s+/g, '').toLowerCase();
		const visible = element => {
			if (!element) return false;
			const style = window.getComputedStyle(element);
			if (!style || style.display === 'none' || style.visibility === 'hidden' || Number(style.opacity || '1') === 0) return false;
			const rect = element.getBoundingClientRect();
			return rect.width > 0 && rect.height > 0;
		};
		const loginLabels = new Set(['登录', '登入', 'login', 'signin', 'log in', 'sign in'].map(normalize));
		const loginButtons = Array.from(document.querySelectorAll('button, a')).filter(element => visible(element) && loginLabels.has(normalize(element.textContent))).length;
		const chartRoots = Array.from(document.querySelectorAll('.echarts-for-react'));
		const protectedCharts = chartRoots.slice(0, 2);
		const unlockedCharts = protectedCharts.filter(root => !!root.querySelector('canvas')).length;
		const pathname = String(location.pathname || '').toLowerCase();
		return {
			url: String(location.href || ''),
			onCoinglass: /(^|\.)coinglass\.com$/i.test(String(location.hostname || '')),
			onTarget: pathname.includes('/futures/liquidationmap'),
			loginGate: bodyText.includes('登录解锁更多内容') || /log\s*in\s*to\s*unlock/i.test(bodyText) || /sign\s*in\s*to\s*unlock/i.test(bodyText),
			loginButtons,
			chartRoots: chartRoots.length,
			unlockedCharts
		};
	})()`
}

func webDataSourceCaptureDeadline(ctx context.Context, now time.Time, minimumWait time.Duration) time.Time {
	deadline := now.Add((defaultWebDataSourceTimeoutSec - 2) * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		contextDeadline := ctxDeadline.Add(-2 * time.Second)
		if contextDeadline.Before(deadline) {
			deadline = contextDeadline
		}
	}
	if minimumDeadline := now.Add(minimumWait); deadline.Before(minimumDeadline) {
		deadline = minimumDeadline
	}
	return deadline
}

func webDataSourceChromeOptions(chromePath, profileDir string, startMinimized bool) []chromedp.ExecAllocatorOption {
	windowPosition := "80,80"
	if startMinimized {
		windowPosition = "-32000,-32000"
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.Flag("headless", false),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
		chromedp.Flag("disable-session-crashed-bubble", true),
		chromedp.Flag("hide-crash-restore-bubble", true),
		chromedp.UserAgent("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"),
		chromedp.UserDataDir(profileDir),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("window-position", windowPosition),
		chromedp.WindowSize(1440, 900),
	)
	if startMinimized {
		opts = append(opts,
			chromedp.Flag("start-minimized", true),
		)
	}
	return opts
}

func minimizeBrowserWindow(ctx context.Context) error {
	return chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		windowID, _, err := browser.GetWindowForTarget().Do(ctx)
		if err != nil {
			return err
		}
		return browser.SetWindowBounds(windowID, &browser.Bounds{WindowState: browser.WindowStateMinimized}).Do(ctx)
	}))
}

func dispatchMouseClick(ctx context.Context, x, y float64) error {
	if err := input.DispatchMouseEvent(input.MouseMoved, x, y).Do(ctx); err != nil {
		return err
	}
	if err := input.DispatchMouseEvent(input.MousePressed, x, y).WithButton(input.Left).WithClickCount(1).Do(ctx); err != nil {
		return err
	}
	return input.DispatchMouseEvent(input.MouseReleased, x, y).WithButton(input.Left).WithClickCount(1).Do(ctx)
}

func webDataSourceFindTargetPanelJS() string {
	return `(() => {
		const isExchangeMap = text => /exchange\s+liquidation\s+map|交易所.{0,12}(清算|爆仓).{0,8}(地图|图)/i.test(String(text || '').replace(/\s+/g, ' '));
		const isPeriodRoot = root => {
			if (!root) return false;
			const btn = root.querySelector('button[role="combobox"]');
			const hidden = root.querySelector('input[aria-hidden="true"]');
			if (!btn || !hidden) return false;
			const value = String(hidden.value || hidden.getAttribute('value') || '').trim();
			return ['1', '7', '30'].includes(value);
		};
		const inputs = Array.from(document.querySelectorAll('input.MuiAutocomplete-input[role="combobox"]'))
			.filter(input => input.offsetParent !== null);
		for (const input of inputs) {
			let container = input.parentElement;
			for (let depth = 0; depth < 12 && container; depth++) {
				const periodRoots = Array.from(container.querySelectorAll('div.MuiSelect-root')).filter(isPeriodRoot);
				const chartRoot = container.querySelector('.echarts-for-react');
				const chartCount = container.querySelectorAll('.echarts-for-react').length;
				const panelText = String(container.innerText || container.textContent || '').replace(/\s+/g, ' ');
				if (periodRoots.length === 1 && chartRoot && chartCount === 1 && isExchangeMap(panelText)) {
					return container;
				}
				container = container.parentElement;
			}
		}
		return null;
	})()`
}

func webDataSourceFindPeriodRootJS(findTargetPanelJS string) string {
	return `(() => {
		const panel = ` + findTargetPanelJS + `;
		if (!panel) return null;
		return Array.from(panel.querySelectorAll('div.MuiSelect-root')).find(root => {
			const btn = root.querySelector('button[role="combobox"]');
			const hidden = root.querySelector('input[aria-hidden="true"]');
			return !!btn && !!hidden && ['1', '7', '30'].includes(String(hidden.value || hidden.getAttribute('value') || '').trim());
		}) || null;
	})()`
}

func normalizeWebDataSourceSymbol(raw string) string {
	symbol := strings.ToUpper(strings.TrimSpace(raw))
	switch symbol {
	case "BTC", "BTCUSDT":
		return "BTC"
	case "ETH", "ETHUSDT", "":
		return "ETH"
	default:
		return "ETH"
	}
}

func isCoinglassSymbolValue(raw, targetSymbol string) bool {
	targetSymbol = normalizeWebDataSourceSymbol(targetSymbol)
	value := strings.ToUpper(strings.TrimSpace(raw))
	if value == "" {
		return false
	}
	if value == targetSymbol || value == targetSymbol+"USDT" {
		return true
	}
	tokens := strings.FieldsFunc(value, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '/' || r == '-')
	})
	for _, token := range tokens {
		compact := strings.NewReplacer("/", "", "-", "").Replace(strings.TrimSpace(token))
		if token == targetSymbol || compact == targetSymbol+"USDT" {
			return true
		}
	}
	return false
}

func isCoinglassETHSymbolValue(raw string) bool {
	return isCoinglassSymbolValue(raw, "ETH")
}

func validateWebDataSourcePayloadRange(symbol string, rangeLow, rangeHigh float64) error {
	limit := 20000.0
	if normalizeWebDataSourceSymbol(symbol) == "BTC" {
		limit = 250000.0
	}
	if rangeLow <= 0 || rangeHigh <= 0 {
		return nil
	}
	if rangeLow > limit || rangeHigh > limit {
		return fmt.Errorf("coinglass %s payload price range exceeds %.0f: [%.2f, %.2f]", normalizeWebDataSourceSymbol(symbol), limit, rangeLow, rangeHigh)
	}
	return nil
}

func validateWebDataSourceETHPayloadRange(rangeLow, rangeHigh float64) error {
	return validateWebDataSourcePayloadRange("ETH", rangeLow, rangeHigh)
}

func webDataSourceExtractChartPayloadJS(findTargetPanelJS string) string {
	return `(() => {
		const panel = ` + findTargetPanelJS + `;
		if (!panel) return null;
		const chartRoot = panel.querySelector('.echarts-for-react');
		if (!chartRoot) return null;
		const debug = {
			reason: '',
			targets: 0,
			payloadFrom: '',
			optionFrom: '',
			series: 0,
			dataSeries: 0,
			points: 0,
			currentPrice: 0,
			sampleSeries: []
		};
		const targets = [chartRoot].concat(Array.from(chartRoot.querySelectorAll('*'))).filter(Boolean);
		let owner = chartRoot.parentElement;
		for (let depth = 0; owner && depth < 12; depth++, owner = owner.parentElement) {
			targets.push(owner);
			if (owner === panel) break;
		}
		debug.targets = targets.length;
		let inst = null;
		let option = null;
		let reactPayload = null;
		if (window.echarts && typeof window.echarts.getInstanceByDom === 'function') {
			for (const target of targets) {
				try {
					inst = window.echarts.getInstanceByDom(target);
				} catch (_) {}
				if (inst && typeof inst.getOption === 'function') {
					option = inst.getOption();
					debug.optionFrom = 'window.echarts';
					break;
				}
			}
		}
		const isObject = value => value && (typeof value === 'object' || typeof value === 'function');
		const isOption = value => isObject(value) && Array.isArray(value.series);
		const isLiquidationPayload = value => {
			if (!isObject(value) || !isObject(value.liqMapV2)) return false;
			try {
				return Object.keys(value.liqMapV2).length > 0;
			} catch (_) {
				return false;
			}
		};
		const payloadFromCandidate = value => {
			if (!isObject(value)) return null;
			const candidates = [value];
			for (const key of ['data', 'state', 'props', 'memoizedProps', 'pendingProps', 'memoizedState']) {
				try {
					const child = value[key];
					if (!isObject(child)) continue;
					candidates.push(child);
					if (isObject(child.data)) candidates.push(child.data);
				} catch (_) {}
			}
			try {
				if (isObject(value.stateNode)) {
					candidates.push(value.stateNode);
					if (isObject(value.stateNode.state)) candidates.push(value.stateNode.state);
					if (isObject(value.stateNode.state && value.stateNode.state.data)) candidates.push(value.stateNode.state.data);
				}
			} catch (_) {}
			return candidates.find(isLiquidationPayload) || null;
		};
		const optionFromCandidate = value => {
			if (!isObject(value)) return null;
			try {
				if (typeof value.getOption === 'function') {
					const got = value.getOption();
					if (isOption(got)) return got;
				}
			} catch (_) {}
			const keys = ['option', '_option'];
			for (const key of keys) {
				try {
					if (isOption(value[key])) return value[key];
				} catch (_) {}
			}
			const propKeys = ['props', 'memoizedProps', 'pendingProps', 'state', 'memoizedState'];
			for (const key of propKeys) {
				try {
					const child = value[key];
					if (isObject(child)) {
						if (isOption(child.option)) return child.option;
						if (isOption(child.echartsOption)) return child.echartsOption;
					}
				} catch (_) {}
			}
			return null;
		};
		for (const target of targets) {
			let keys = [];
			try {
				keys = Object.getOwnPropertyNames(target).filter(key => {
					const lower = key.toLowerCase();
					return lower.includes('reactfiber') || lower.includes('reactinternalinstance') || lower.includes('reactprops');
				});
			} catch (_) {}
			for (const key of keys) {
				let fiber = null;
				try { fiber = target[key]; } catch (_) {}
				for (let depth = 0; fiber && depth < 40; depth++) {
					if (!reactPayload) reactPayload = payloadFromCandidate(fiber);
					if (!isOption(option)) {
						const found = optionFromCandidate(fiber);
						if (isOption(found)) {
							option = found;
							debug.optionFrom = 'react-owner';
						}
					}
					if (reactPayload && isOption(option)) break;
					try { fiber = fiber.return || null; } catch (_) { fiber = null; }
				}
				if (reactPayload && isOption(option)) break;
			}
			if (reactPayload && isOption(option)) break;
		}
		if (reactPayload && !isOption(option)) {
			debug.payloadFrom = 'react-owner';
			const payload = Object.assign({}, reactPayload);
			payload.source = 'react-state';
			payload.debug = debug;
			return payload;
		}
		if (!isOption(option)) {
			const queue = [];
			const seen = new WeakSet();
			const push = (value, depth) => {
				if (!isObject(value) || depth > 8 || queue.length > 12000) return;
				if (seen.has(value)) return;
				seen.add(value);
				queue.push({value, depth});
			};
			for (const target of targets) {
				push(target, 0);
				try {
					for (const key of Object.getOwnPropertyNames(target)) {
						if (key.toLowerCase().includes('react') || key.toLowerCase().includes('echart')) {
							push(target[key], 0);
						}
					}
				} catch (_) {}
			}
			for (let i = 0; i < queue.length; i++) {
				const item = queue[i];
				const found = optionFromCandidate(item.value);
				if (isOption(found)) {
					option = found;
					debug.optionFrom = 'object-graph';
					break;
				}
				if (item.depth >= 8) continue;
				let keys = [];
				try {
					keys = Object.getOwnPropertyNames(item.value);
				} catch (_) {}
				for (const key of keys) {
					if (key === 'parentNode' || key === 'ownerDocument' || key === 'documentElement' || key === 'body' || key === 'window') continue;
					try {
						push(item.value[key], item.depth + 1);
					} catch (_) {}
				}
			}
		}
		if (!isOption(option)) {
			debug.reason = 'echarts option not found';
			return {source:'echarts', rangeLow:0, rangeHigh:0, long:[], short:[], debug};
		}
		debug.series = option.series.length;
		const toNumber = value => {
			if (typeof value === 'number' && Number.isFinite(value)) return value;
			if (typeof value === 'string') {
				const match = value.replace(/,/g, '').match(/-?\d+(?:\.\d+)?/);
				const cleaned = match ? match[0] : '';
				const num = Number(cleaned);
				return Number.isFinite(num) ? num : 0;
			}
			return 0;
		};
		const axisArrays = [];
		const pushAxis = axis => {
			if (!axis) return;
			const list = Array.isArray(axis) ? axis : [axis];
			for (const item of list) {
				if (item && Array.isArray(item.data) && item.data.length) {
					axisArrays.push(item.data);
				}
			}
		};
		pushAxis(option.xAxis);
		const axisData = axisArrays.find(arr => Array.isArray(arr) && arr.length) || [];
		const datasets = (Array.isArray(option.dataset) ? option.dataset : [option.dataset]).filter(Boolean);
		const datasetForSeries = series => {
			const idx = Number(series && series.datasetIndex);
			const dataset = Number.isInteger(idx) && datasets[idx] ? datasets[idx] : datasets[0];
			if (!dataset) return [];
			const source = dataset.source || dataset.data;
			return Array.isArray(source) ? source : [];
		};
		const stripDatasetHeader = source => {
			if (!Array.isArray(source) || !source.length) return source || [];
			const first = source[0];
			if (Array.isArray(first) && first.some(cell => typeof cell === 'string' && !Number.isFinite(Number(cell)))) {
				return source.slice(1);
			}
			return source;
		};
		const knownExchanges = ['Binance', 'OKX', 'Bybit', 'Bitget', 'Gate', 'MEXC', 'HTX', 'KuCoin', 'Deribit', 'BitMEX', 'Hyperliquid'];
		const inferKnownExchange = name => {
			for (const label of knownExchanges) {
				if (String(name || '').toLowerCase().includes(label.toLowerCase())) {
					return label;
				}
			}
			return '';
		};
		const inferExchange = name => {
			return inferKnownExchange(name) || String(name || 'UNKNOWN').trim() || 'UNKNOWN';
		};
		const inferLeverage = name => {
			const match = String(name || '').match(/(?:^|[^0-9])(10|25|50|100)\s*x/i);
			return match ? match[1] + 'x' : '';
		};
		const input = panel.querySelector('input.MuiAutocomplete-input[role="combobox"]');
		const selectedExchange = input ? inferKnownExchange(input.value) : '';
		const numericIndexes = row => {
			const indexes = [];
			if (!Array.isArray(row)) return indexes;
			for (let i = 0; i < row.length; i++) {
				if (toNumber(row[i]) !== 0) indexes.push(i);
			}
			return indexes;
		};
		const encodedIndex = (series, key, fallback) => {
			const enc = series && series.encode ? series.encode[key] : null;
			if (typeof enc === 'number') return enc;
			if (Array.isArray(enc) && typeof enc[0] === 'number') return enc[0];
			return fallback;
		};
		const findCurrentPrice = () => {
			let best = 0;
			const seen = new WeakSet();
			const walk = (node, key, depth) => {
				if (best > 0 || depth > 7 || node == null) return;
				if (typeof node === 'number') {
					const lk = String(key || '').toLowerCase();
					if ((lk.includes('current') || lk.includes('last') || lk.includes('mark')) && node > 0) best = node;
					return;
				}
				if (typeof node === 'string') {
					const text = node.replace(/,/g, '');
					if (text.includes('当前价格') || text.toLowerCase().includes('current')) {
						const match = text.match(/(\d+(?:\.\d+)?)/);
						if (match) best = Number(match[1]) || 0;
					}
					return;
				}
				if (!isObject(node) || seen.has(node)) return;
				seen.add(node);
				if (Array.isArray(node)) {
					for (let i = 0; i < node.length; i++) walk(node[i], key, depth + 1);
					return;
				}
				if (node.xAxis != null && toNumber(node.xAxis) > 0 && String(node.name || '').includes('当前')) {
					best = toNumber(node.xAxis);
					return;
				}
				if (Array.isArray(node.coord) && toNumber(node.coord[0]) > 0 && String(node.name || '').includes('当前')) {
					best = toNumber(node.coord[0]);
					return;
				}
				for (const childKey of Object.keys(node)) walk(node[childKey], childKey, depth + 1);
			};
			walk(option, '', 0);
			return best;
		};
		const currentPrice = findCurrentPrice();
		debug.currentPrice = currentPrice;
		const extractPoint = (item, idx, series) => {
			if (Array.isArray(item)) {
				const xIdx = encodedIndex(series, 'x', 0);
				let yIdx = encodedIndex(series, 'y', 1);
				const nums = numericIndexes(item);
				if (!(yIdx >= 0) || yIdx === xIdx || !(toNumber(item[yIdx]) > 0)) {
					yIdx = nums.find(i => i !== xIdx && toNumber(item[i]) > 0) ?? 1;
				}
				let price = toNumber(item[xIdx]);
				if (!(price > 0)) price = toNumber(axisData[idx]);
				const value = toNumber(item[yIdx]);
				return {price, value};
			}
			if (item && typeof item === 'object') {
				if (Array.isArray(item.value)) {
					return extractPoint(item.value, idx, series);
				}
				const price = toNumber(item.price ?? item.x ?? axisData[idx]);
				const value = toNumber(item.value ?? item.y ?? item.amount ?? item.notional);
				return {price, value};
			}
			return {price: toNumber(axisData[idx]), value: toNumber(item)};
		};
		const payload = {
			source: 'echarts',
			rangeLow: 0,
			rangeHigh: 0,
			long: [],
			short: [],
			seriesMeta: []
		};
		for (const series of option.series) {
			if (!series) continue;
			let seriesData = Array.isArray(series.data) && series.data.length ? series.data : stripDatasetHeader(datasetForSeries(series));
			if (!Array.isArray(seriesData) || !seriesData.length) continue;
			const name = String(series.name || '').trim();
			const lower = name.toLowerCase();
			const leverage = inferLeverage(name);
			const aggregate = lower.includes('cumulative') || lower.includes('total') || name.includes('累计') || name.includes('总');
			let explicitSide = '';
			if (lower.includes('long') || name.includes('多')) explicitSide = 'long';
			if (lower.includes('short') || name.includes('空')) explicitSide = 'short';
			const exchange = selectedExchange || inferExchange(name);
			let nonZero = 0;
			for (let idx = 0; idx < seriesData.length; idx++) {
				const parsed = extractPoint(seriesData[idx], idx, series);
				const price = parsed.price;
				const rawValue = parsed.value;
				if (!(price > 0) || !(Math.abs(rawValue) > 0)) continue;
				let side = explicitSide;
				if (!side && currentPrice > 0) {
					if (price < currentPrice) side = 'long';
					if (price > currentPrice) side = 'short';
				}
				if (!side) side = rawValue >= 0 ? 'long' : 'short';
				const point = {
					price,
					value: Math.abs(rawValue),
					exchange,
					leverage
				};
				if (!aggregate || option.series.length <= 2) {
					payload[side].push(point);
				}
				nonZero++;
			}
			payload.seriesMeta.push({
				name,
				exchange,
				leverage,
				side: explicitSide || 'signed',
				aggregate,
				type: String(series.type || ''),
				dataLen: seriesData.length,
				nonZero
			});
			debug.sampleSeries.push({name, type:String(series.type || ''), dataLen:seriesData.length, nonZero, aggregate});
			if (nonZero > 0) debug.dataSeries++;
		}
		const prices = payload.long.concat(payload.short).map(point => Number(point.price || 0)).filter(price => price > 0);
		debug.points = prices.length;
		if (!prices.length) {
			debug.reason = 'no price/value points extracted';
			payload.debug = debug;
			return payload;
		}
		payload.rangeLow = Math.min(...prices);
		payload.rangeHigh = Math.max(...prices);
		if (currentPrice > 0) payload.lastPrice = currentPrice;
		payload.debug = debug;
		return payload;
	})()`
}

func webDataSourceExtractChartAxesJS(findTargetPanelJS string) string {
	return `(() => {
		const panel = ` + findTargetPanelJS + `;
		if (!panel) return null;
		const chartRoot = panel.querySelector('.echarts-for-react');
		if (!chartRoot) return null;
		const isChartInstance = value => !!value && typeof value.getOption === 'function' && (typeof value.getModel === 'function' || !!value._model);
		const targets = [chartRoot].concat(Array.from(chartRoot.querySelectorAll('*')).filter(Boolean));
		let owner = chartRoot.parentElement;
		for (let depth = 0; owner && depth < 12; depth++, owner = owner.parentElement) {
			targets.push(owner);
			if (owner === panel) break;
		}
		let instance = null;
		if (window.echarts && typeof window.echarts.getInstanceByDom === 'function') {
			for (const target of targets) {
				try { instance = window.echarts.getInstanceByDom(target); } catch (_) { instance = null; }
				if (isChartInstance(instance)) break;
				instance = null;
			}
		}
		if (!instance) {
			const queue = [];
			const seen = new WeakSet();
			const push = (value, depth) => {
				if (!value || (typeof value !== 'object' && typeof value !== 'function') || depth > 10 || queue.length >= 12000) return;
				if (typeof value.nodeType === 'number' || seen.has(value)) return;
				seen.add(value);
				queue.push({value, depth});
			};
			for (const target of targets) {
				try {
					for (const key of Object.getOwnPropertyNames(target)) {
						const lower = key.toLowerCase();
						if (lower.includes('reactfiber') || lower.includes('reactinternalinstance') || lower.includes('reactprops') || lower.includes('echart')) push(target[key], 0);
					}
				} catch (_) {}
			}
			for (let i = 0; i < queue.length; i++) {
				const item = queue[i];
				const value = item.value;
				if (isChartInstance(value)) {
					instance = value;
					break;
				}
				try {
					if (typeof value.getEchartsInstance === 'function') {
						const nested = value.getEchartsInstance();
						if (isChartInstance(nested)) { instance = nested; break; }
						push(nested, item.depth + 1);
					}
				} catch (_) {}
				if (item.depth >= 10) continue;
				let keys = [];
				try { keys = Object.getOwnPropertyNames(value); } catch (_) {}
				for (const key of keys) {
					if (key === 'parentNode' || key === 'ownerDocument' || key === 'documentElement' || key === 'body' || key === 'window' || key === 'document') continue;
					try { push(value[key], item.depth + 1); } catch (_) {}
				}
			}
		}
		if (!instance) return null;
		const option = instance.getOption() || {};
		const axisOptions = Array.isArray(option.yAxis) ? option.yAxis : (option.yAxis ? [option.yAxis] : []);
		const model = typeof instance.getModel === 'function' ? instance.getModel() : instance._model;
		const extractAxis = index => {
			try {
				const axisModel = model.getComponent('yAxis', index);
				const scale = axisModel && axisModel.axis && axisModel.axis.scale;
				if (!axisModel || !scale || typeof scale.getExtent !== 'function') return null;
				const extent = scale.getExtent();
				const min = Number(extent && extent[0]);
				const max = Number(extent && extent[1]);
				if (!Number.isFinite(min) || !Number.isFinite(max) || !(max > min)) return null;
				const axisOption = axisOptions[index] || axisModel.option || {};
				const compactLabel = value => {
					const n = Number(value);
					const abs = Math.abs(n);
					const unit = abs >= 1e9 ? 1e9 : abs >= 1e6 ? 1e6 : abs >= 1e3 ? 1e3 : 1;
					const suffix = unit === 1e9 ? 'B' : unit === 1e6 ? 'M' : unit === 1e3 ? 'K' : '';
					if (!suffix) return String(Math.round(n * 100) / 100);
					const scaled = n / unit;
					const truncated = Math.trunc(scaled * 100) / 100;
					return truncated.toFixed(2) + suffix;
				};
				const labelFor = (tick, fallback, tickIndex) => {
					const value = Number(tick && typeof tick === 'object' ? tick.value : tick);
					const axisFormatter = axisOption.axisLabel && axisOption.axisLabel.formatter;
					if (typeof axisFormatter === 'function') {
						try {
							const formatted = axisFormatter(value, Number(tickIndex || 0));
							if (formatted != null && String(formatted).trim() !== '') {
								const text = String(formatted).trim();
								return /^[-+]?\d+(?:\.\d+)?$/.test(text) ? compactLabel(value) : text;
							}
						} catch (_) {}
					} else if (typeof axisFormatter === 'string') {
						return axisFormatter.replace(/\{value\}/g, String(value));
					}
					try {
						const label = axisModel.getFormattedLabel(tick, Number(tickIndex || 0));
						if (label != null && String(label).trim() !== '') {
							const text = String(label).trim();
							return /^[-+]?\d+(?:\.\d+)?$/.test(text) ? compactLabel(value) : text;
						}
					} catch (_) {}
					return Number.isFinite(value) ? compactLabel(value) : String(fallback);
				};
				const rawTicks = typeof scale.getTicks === 'function' ? scale.getTicks() : [];
				const ticks = [];
				for (let i = 0; i < rawTicks.length; i++) {
					const tick = rawTicks[i];
					const value = Number(tick && typeof tick === 'object' ? tick.value : tick);
					if (!Number.isFinite(value)) continue;
					ticks.push({value, label: labelFor(tick, value, i)});
				}
				let interval = 0;
				try { interval = Number(typeof scale.getInterval === 'function' ? scale.getInterval() : 0); } catch (_) {}
				if (!(interval > 0) && ticks.length > 1) {
					for (let i = 1; i < ticks.length; i++) {
						const delta = Math.abs(ticks[i].value - ticks[i - 1].value);
						if (delta > 0 && (!(interval > 0) || delta < interval)) interval = delta;
					}
				}
				return {
					position: String(axisOption.position || ''),
					min,
					max,
					min_label: labelFor({value: min}, min),
					max_label: labelFor({value: max}, max),
					interval,
					ticks
				};
			} catch (_) { return null; }
		};
		const axes = axisOptions.map((_, index) => extractAxis(index)).filter(Boolean);
		let left = axes.find(axis => axis.position === 'left') || null;
		let right = axes.find(axis => axis.position === 'right') || null;
		if (!left && axes.length) left = axes[0];
		if (!right && axes.length > 1) right = axes.find(axis => axis !== left) || axes[1];
		if (!left && !right) return null;
		const clean = axis => axis ? ({min: axis.min, max: axis.max, min_label: axis.min_label, max_label: axis.max_label, interval: axis.interval, ticks: axis.ticks}) : null;
		return {left: clean(left), right: clean(right)};
	})()`
}

func (m *WebDataSourceManager) runLoggedStep(ctx context.Context, progress *webDataSourceProgress, step string, fn func() (string, error)) error {
	progress.setAction(step)
	m.appendStepLog(step, "info", "wait 1s")
	if err := sleepWithContext(ctx, 1*time.Second); err != nil {
		m.appendStepLog(step, "failed", err.Error())
		return err
	}
	detail, err := fn()
	if err != nil {
		m.appendStepLog(step, "failed", err.Error())
		return err
	}
	if strings.TrimSpace(detail) == "" {
		detail = "成功"
	}
	m.appendStepLog(step, "success", detail)
	return nil
}

func (m *WebDataSourceManager) startProgressLogger(ctx context.Context, progress *webDataSourceProgress) func() {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				msg := strings.TrimSpace(progress.action)
				if msg == "" {
					msg = "执行抓取流程"
				}
				totalSec := int(time.Since(progress.startedAt).Seconds())
				stepSec := int(time.Since(progress.stepSince).Seconds())
				log.Printf("webdatasource waiting: t+%ds | step+%ds | %s",
					totalSec,
					stepSec,
					compactConsoleLogText(msg, 96),
				)
			}
		}
	}()
	return func() {
		close(done)
	}
}

func detectChromePath() string {
	candidates := []string{
		os.Getenv("WEBDATASOURCE_CHROME_PATH"),
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files\Chromium\Application\chrome.exe`,
		`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
	}
	for _, p := range candidates {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func (m *WebDataSourceManager) prepareCaptureProfile(ctx context.Context, sourceDir string) (string, func(), error) {
	sourceDir = strings.TrimSpace(sourceDir)
	if sourceDir == "" {
		return "", nil, errors.New("webdatasource profile directory is empty")
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(sourceDir, 0o755); err != nil {
		return "", nil, err
	}
	parentDir := filepath.Dir(sourceDir)
	if parentDir == "" || parentDir == "." {
		parentDir = sourceDir
	}
	runtimeDir, err := os.MkdirTemp(parentDir, filepath.Base(sourceDir)+"_runtime_*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		m.cleanupRuntimeProfile(runtimeDir)
	}
	if err := cloneChromeProfileForCapture(ctx, sourceDir, runtimeDir); err != nil {
		cleanup()
		return "", nil, err
	}
	return runtimeDir, cleanup, nil
}

func (m *WebDataSourceManager) cleanupRuntimeProfile(runtimeDir string) {
	runtimeDir = strings.TrimSpace(runtimeDir)
	if runtimeDir == "" {
		return
	}
	base := filepath.Base(runtimeDir)
	if !strings.HasPrefix(base, webDataSourceRuntimePrefix) && !strings.Contains(base, "_runtime_") {
		if m.app.debug {
			log.Printf("skip webdatasource runtime cleanup for unexpected path: %s", runtimeDir)
		}
		return
	}
	for attempt := 1; attempt <= 8; attempt++ {
		if err := os.RemoveAll(runtimeDir); err == nil {
			return
		} else if attempt == 8 {
			if m.app.debug {
				log.Printf("cleanup webdatasource runtime profile failed: path=%s err=%v", runtimeDir, err)
			}
		}
		time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
	}
}

func (m *WebDataSourceManager) cleanupStaleRuntimeProfiles() {
	cfg := m.loadSettings()
	parentDir := filepath.Dir(strings.TrimSpace(cfg.ProfileDir))
	if parentDir == "" || parentDir == "." {
		wd, err := os.Getwd()
		if err != nil {
			return
		}
		parentDir = wd
	}
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), webDataSourceRuntimePrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) < webDataSourceStaleRuntimeAge {
			continue
		}
		m.cleanupRuntimeProfile(filepath.Join(parentDir, entry.Name()))
	}
}

func cloneChromeProfileForCapture(ctx context.Context, sourceDir, targetDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(sourceDir)
	if err != nil {
		return err
	}
	keepTopLevel := map[string]bool{
		"default":      true,
		"local state":  true,
		"last version": true,
		"variations":   true,
		"first run":    true,
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		nameKey := strings.ToLower(strings.TrimSpace(name))
		if !keepTopLevel[nameKey] || isTransientChromeProfileEntry(nameKey) {
			continue
		}
		srcPath := filepath.Join(sourceDir, name)
		dstPath := filepath.Join(targetDir, name)
		if entry.IsDir() {
			if err := copyChromeProfileDir(ctx, srcPath, dstPath); err != nil {
				return err
			}
			continue
		}
		if err := copyFile(ctx, srcPath, dstPath); err != nil {
			return err
		}
	}
	return nil
}

func copyChromeProfileDir(ctx context.Context, sourceDir, targetDir string) error {
	return filepath.Walk(sourceDir, func(path string, info os.FileInfo, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(targetDir, 0o755)
		}
		baseKey := strings.ToLower(strings.TrimSpace(info.Name()))
		if isTransientChromeProfileEntry(baseKey) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dstPath := filepath.Join(targetDir, rel)
		if info.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}
		return copyFile(ctx, path, dstPath)
	})
}

func isTransientChromeProfileEntry(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "lockfile", "singletonlock", "singletoncookie", "singletonsocket", "devtoolsactiveport",
		"cache", "code cache", "gpucache", "grshadercache", "shadercache",
		"browsermetrics", "deferredbrowsermetrics", "crashpad", "component_crx_cache",
		"extensions_crx_cache", "dawngraphitecache", "dawnwebgpucache",
		"blob_storage", "cache storage", "service worker":
		return true
	default:
		return false
	}
}

func copyFile(ctx context.Context, sourcePath, targetPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceFile, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	info, err := sourceFile.Stat()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	targetFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = targetFile.Close()
		}
	}()
	buf := make([]byte, 256*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := sourceFile.Read(buf)
		if n > 0 {
			if _, err := targetFile.Write(buf[:n]); err != nil {
				return err
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return readErr
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := targetFile.Close(); err != nil {
		return err
	}
	closed = true
	return nil
}

func (m *WebDataSourceManager) captureWindowLegacy(ctx context.Context, chromePath, profileDir string, days int) (map[string]any, capturedPayloadMeta, error) {
	label := map[int]string{1: "1天", 7: "7天", 30: "30天"}[days]
	if label == "" {
		label = fmt.Sprintf("%d天", days)
	}
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, capturedPayloadMeta{}, err
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.Flag("headless", false),
		chromedp.Flag("start-minimized", true),
		chromedp.UserAgent("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"),
		chromedp.UserDataDir(profileDir),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.WindowSize(1440, 900),
	)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	defer cancelAlloc()
	taskCtx, cancelTask := chromedp.NewContext(allocCtx)
	defer cancelTask()

	var ok bool
	if err := chromedp.Run(taskCtx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			_, err := page.AddScriptToEvaluateOnNewDocument(webDataSourceHookJS).Do(ctx)
			return err
		}),
		chromedp.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap"),
		chromedp.Sleep(8*time.Second),
		chromedp.Evaluate(webDataSourceHookJS, nil),
		chromedp.Evaluate(`(() => {
			const headings = Array.from(document.querySelectorAll('h1'));
			let target = null;
			for (const h of headings) {
				const t = (h.textContent || '').trim();
				if (t.includes('交易所清算地图') && !t.includes('Hyperliquid')) { target = h; break; }
			}
			if (!target) return false;
			let container = target;
			for (let i = 0; i < 12; i++) {
				container = container.parentElement;
				if (!container) break;
				const inputs = container.querySelectorAll('.MuiAutocomplete-input');
				const btns = container.querySelectorAll('.MuiSelect-button');
				if (inputs.length > 0 && btns.length > 0) {
					const norm = s => String(s || '').replace(/\s+/g, '').toLowerCase();
					let winBtn = Array.from(btns).find(b => /^(1d|7d|30d|1天|7天|30天|1日|7日|30日)$/.test(norm(b.textContent)));
					if (!winBtn) winBtn = btns[btns.length - 1];
					window._cgSection = {
						inputIdx: Array.from(document.querySelectorAll('.MuiAutocomplete-input')).indexOf(inputs[0]),
						btnIdx: Array.from(document.querySelectorAll('.MuiSelect-button')).indexOf(winBtn)
					};
					return true;
				}
			}
			return false;
		})()`, &ok),
	); err != nil {
		return nil, capturedPayloadMeta{}, err
	}
	if !ok {
		return nil, capturedPayloadMeta{}, errors.New("coinglass section not found")
	}

	var inputIdx, btnIdx int
	if err := chromedp.Run(taskCtx, chromedp.Evaluate(`window._cgSection.inputIdx`, &inputIdx), chromedp.Evaluate(`window._cgSection.btnIdx`, &btnIdx)); err != nil {
		return nil, capturedPayloadMeta{}, err
	}

	js := fmt.Sprintf(`(() => {
		const inputs = document.querySelectorAll('.MuiAutocomplete-input');
		const inp = inputs[%d];
		if (!inp) return false;
		inp.focus();
		inp.value = '';
		inp.dispatchEvent(new Event('input', {bubbles:true}));
		return true;
	})()`, inputIdx)
	if err := chromedp.Run(taskCtx, chromedp.Evaluate(js, &ok)); err != nil || !ok {
		return nil, capturedPayloadMeta{}, errors.New("coinglass symbol input not found")
	}
	if err := chromedp.Run(taskCtx, chromedp.SendKeys(".MuiAutocomplete-input", "ETH"), chromedp.Sleep(1500*time.Millisecond)); err != nil {
		return nil, capturedPayloadMeta{}, err
	}
	if err := chromedp.Run(taskCtx, chromedp.Evaluate(`(() => {
		const all = Array.from(document.querySelectorAll('[role="option"], .MuiOption-root, li[class*="Option"], li[class*="option"]'));
		const exact = all.find(el => el.textContent.trim() === 'ETH' && el.offsetParent !== null);
		if (exact) { exact.click(); return true; }
		return false;
	})()`, &ok)); err != nil {
		return nil, capturedPayloadMeta{}, err
	}

	js = fmt.Sprintf(`(() => {
		const btn = document.querySelectorAll('.MuiSelect-button')[%d];
		if (!btn) return false;
		for (const type of ['pointerdown','mousedown','mouseup','click']) btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
		return true;
	})()`, btnIdx)
	if err := chromedp.Run(taskCtx, chromedp.Evaluate(js, &ok), chromedp.Sleep(1200*time.Millisecond)); err != nil || !ok {
		return nil, capturedPayloadMeta{}, errors.New("coinglass window selector not found")
	}

	windowIdx := map[int]int{1: 0, 7: 1, 30: 2}[days]
	js = fmt.Sprintf(`(() => {
		const norm = s => String(s || '').replace(/\s+/g, '').toLowerCase();
		const want = norm(%q);
		const dayNum = String(%d);
		const wants = [want, dayNum + 'd', dayNum + '天', dayNum + '日', dayNum + 'day', dayNum + 'days'];
		const optionSel = '[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"], li[class*="MenuItem"], [data-value]';
		const all = Array.from(document.querySelectorAll(optionSel)).filter(el => el.offsetParent !== null);
		const candidates = all.map((el, i) => ({el, i, text: norm(el.textContent), value: norm(el.getAttribute('data-value') || el.getAttribute('value') || '')}));
		let hit = candidates.find(x => wants.includes(x.text) || wants.includes(x.value));
		if (!hit) hit = candidates.find(x => wants.some(w => x.text.includes(w) || x.value.includes(w)));
		if (!hit) hit = candidates.find(x => x.text === dayNum || x.value === dayNum);
		if (!hit && candidates[%d]) hit = candidates[%d];
		if (hit) { for (const type of ['pointerdown','mousedown','mouseup','click']) hit.el.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window})); return true; }
		return false;
	})()`, label, days, windowIdx, windowIdx)
	if err := chromedp.Run(taskCtx, chromedp.Evaluate(js, &ok), chromedp.Sleep(2*time.Second)); err != nil || !ok {
		return nil, capturedPayloadMeta{}, errors.New("coinglass target window option not found")
	}

	if err := chromedp.Run(taskCtx, chromedp.Evaluate(`(() => {
		const btns = Array.from(document.querySelectorAll('button')).filter(b => b.querySelector('svg') && b.textContent.trim() === '' && b.offsetParent !== null);
		if (btns.length) { btns[btns.length - 1].click(); return true; }
		return false;
	})()`, &ok)); err != nil || !ok {
		return nil, capturedPayloadMeta{}, errors.New("coinglass refresh button not found")
	}

	deadline := time.Now().Add((defaultWebDataSourceTimeoutSec - 2) * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		deadline = ctxDeadline.Add(-2 * time.Second)
	}
	if minDeadline := time.Now().Add(5 * time.Second); deadline.Before(minDeadline) {
		deadline = minDeadline
	}
	for time.Now().Before(deadline) {
		var data map[string]any
		if err := chromedp.Run(taskCtx, chromedp.Evaluate(`window._liqData`, &data)); err == nil && len(data) > 0 {
			meta := capturedPayloadMeta{
				RangeLow:  toFloatFromAny(data["rangeLow"]),
				RangeHigh: toFloatFromAny(data["rangeHigh"]),
			}
			var logs []any
			_ = chromedp.Run(taskCtx, chromedp.Evaluate(`window._liqLog || []`, &logs))
			meta.HookHits = len(logs)
			return data, meta, nil
		}
		select {
		case <-ctx.Done():
			return nil, capturedPayloadMeta{}, ctx.Err()
		case <-time.After(1200 * time.Millisecond):
		}
	}
	return nil, capturedPayloadMeta{}, errors.New("timed out waiting for coinglass liqMapV2 payload")
}

/*
func (m *WebDataSourceManager) newCaptureSession(ctx context.Context, chromePath, profileDir string, progress *webDataSourceProgress) (*webDataSourceSession, error) {
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	opts := webDataSourceChromeOptions(chromePath, profileDir, true)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	taskCtx, cancelTask := chromedp.NewContext(allocCtx)
	session := &webDataSourceSession{
		taskCtx: taskCtx,
		cancel: func() {
			cancelTask()
			cancelAlloc()
		},
	}

	var ok bool
	progress.setAction("打开 coinglass 页面")
	if err := chromedp.Run(session.taskCtx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			_, err := page.AddScriptToEvaluateOnNewDocument(webDataSourceHookJS).Do(ctx)
			return err
		}),
		chromedp.ActionFunc(func(ctx context.Context) error {
			_, _, _, _, err := page.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap").Do(ctx)
			return err
		}),
	); err != nil {
		session.close()
		return nil, err
	}

	progress.setAction("等待页面首屏 3 秒")
	select {
	case <-session.taskCtx.Done():
		session.close()
		return nil, session.taskCtx.Err()
	case <-time.After(3 * time.Second):
	}

	progress.setAction("注入页面数据抓取钩子")
	if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceHookJS, nil)); err != nil {
		session.close()
		return nil, err
	}

	progress.setAction("查找 BTC 搜索输入框控件")
	var searchInputInfo struct {
		Found       bool   `json:"found"`
		ID          string `json:"id"`
		Value       string `json:"value"`
		Placeholder string `json:"placeholder"`
		ClassName   string `json:"className"`
	}
	if err := chromedp.Run(session.taskCtx,
		chromedp.Evaluate(`(() => {
			const inputs = Array.from(document.querySelectorAll('input[role="combobox"]'));
			const hit = inputs.find(el => {
				const ph = (el.getAttribute('placeholder') || '').trim();
				const val = (el.value || '').trim();
				const cls = (el.className || '').toString();
				return ph === '搜索' && val === 'BTC' && cls.includes('MuiAutocomplete-input');
			});
			if (!hit) { /*
				return {found:false, id:'', value:'', placeholder:'', className:''};
			}
			return {
				found: true,
				id: hit.id || '',
				value: hit.value || '',
				placeholder: hit.getAttribute('placeholder') || '',
				className: hit.className || ''
			};
		})()`, &searchInputInfo),
	); err != nil {
		session.close()
		return nil, err
	}
	if searchInputInfo.Found {
		log.Printf("webdatasource 找到 BTC 搜索输入框: id=%q value=%q placeholder=%q class=%q", searchInputInfo.ID, searchInputInfo.Value, searchInputInfo.Placeholder, searchInputInfo.ClassName)
	} else {
		log.Printf("webdatasource 没有找到 BTC 搜索输入框")
	}

	progress.setAction("查找比特币交易所清算地图的币对下拉框和周期下拉框")
	var sectionInfo struct {
		TitleText string `json:"title_text"`
		SymbolBtnIdx int `json:"symbolBtnIdx"`
		BtnIdx    int    `json:"btnIdx"`
		CanvasIdx int    `json:"canvasIdx"`
	}
	if err := chromedp.Run(session.taskCtx,
		chromedp.Evaluate(`(() => {
			const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
				const t = (h.textContent || '').trim();
				return (t.includes('交易所清算地图') || t.includes('Exchange Liquidation Map')) && !t.includes('Hyperliquid');
			});
			if (!title) return null;
			let container = title;
			for (let i = 0; i < 12; i++) {
				container = (i === 0 ? title : container.parentElement);
				if (!container) break;
				const btns = container.querySelectorAll('button.MuiSelect-button');
				const canvas = container.querySelector('canvas');
				if (btns.length >= 2 && canvas) {
					const data = {
						title_text: (title.textContent || '').trim(),
						symbolBtnIdx: Array.from(document.querySelectorAll('button.MuiSelect-button')).indexOf(btns[0]),
						btnIdx: Array.from(document.querySelectorAll('button.MuiSelect-button')).indexOf(btns[1]),
						canvasIdx: Array.from(document.querySelectorAll('canvas')).indexOf(canvas)
					};
					window._cgSection = data;
					return data;
				}
			}
			return null;
		})()`, &sectionInfo),
		); err != nil {
		session.close()
		return nil, err
	}
	if sectionInfo.TitleText == "" || sectionInfo.SymbolBtnIdx < 0 || sectionInfo.BtnIdx < 0 || sectionInfo.CanvasIdx < 0 {
		log.Printf("webdatasource 没有找到下拉框: 比特币交易所清算地图")
		session.close()
		return nil, errors.New("coinglass section not found")
	}
	log.Printf("webdatasource 找到下拉框: title=%q symbol_button_idx=%d period_button_idx=%d canvas_idx=%d", sectionInfo.TitleText, sectionInfo.SymbolBtnIdx, sectionInfo.BtnIdx, sectionInfo.CanvasIdx)

	if err := chromedp.Run(session.taskCtx,
		chromedp.Evaluate(`window._cgSection.symbolBtnIdx`, &session.symbolBtnIdx),
		chromedp.Evaluate(`window._cgSection.btnIdx`, &session.btnIdx),
		chromedp.Evaluate(`window._cgSection.canvasIdx`, &session.canvasIdx),
	); err != nil {
		session.close()
		return nil, err
	}

	progress.setAction("打开币对下拉框")
	log.Printf("webdatasource 准备点击币对下拉框: symbol_button_idx=%d", session.symbolBtnIdx)
	js := fmt.Sprintf(`(() => {
		const btns = document.querySelectorAll('button.MuiSelect-button');
		const btn = btns[%d];
		if (!btn) return false;
		for (const type of ['pointerdown','mousedown','mouseup','click']) btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
		return true;
	})()`, session.symbolBtnIdx)
	if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(js, &ok)); err != nil || !ok {
		session.close()
		return nil, errors.New("coinglass symbol selector not found")
	}
	if err := chromedp.Run(session.taskCtx, chromedp.Sleep(800*time.Millisecond)); err != nil {
		session.close()
		return nil, err
	}

	progress.setAction("选择第二个 ETH 币对选项")
	var pickedOption string
	if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
		const all = Array.from(document.querySelectorAll('[role="option"], .MuiOption-root, li[class*="Option"], li[class*="option"]'));
		const visible = all.filter(el => el.offsetParent !== null);
		const exact = visible.filter(el => (el.textContent || '').trim() === 'ETH');
		if (exact.length >= 2) { exact[1].click(); return (exact[1].textContent || '').trim(); }
		if (exact.length === 1) { exact[0].click(); return (exact[0].textContent || '').trim(); }
		const fuzzy = visible.filter(el => (el.textContent || '').toUpperCase().includes('ETH'));
		if (fuzzy.length >= 2) { fuzzy[1].click(); return (fuzzy[1].textContent || '').trim(); }
		if (fuzzy.length === 1) { fuzzy[0].click(); return (fuzzy[0].textContent || '').trim(); }
		return '';
	})()`, &pickedOption)); err != nil || strings.TrimSpace(pickedOption) == "" {
		session.close()
		return nil, errors.New("coinglass ETH option not found")
	}
	log.Printf("webdatasource found symbol option: %q", pickedOption)

	progress.setAction("查找 EChart canvas")
	js = fmt.Sprintf(`(() => {
		const all = document.querySelectorAll('canvas');
		const cv = all[%d];
		return !!cv;
	})()`, session.canvasIdx)
	if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(js, &ok)); err != nil || !ok {
		session.close()
		return nil, errors.New("coinglass chart canvas not found")
	}
	return session, nil
}

*/

func (m *WebDataSourceManager) newCaptureSession(ctx context.Context, chromePath, profileDir string, progress *webDataSourceProgress) (*webDataSourceSession, error) {
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.Flag("headless", false),
		chromedp.UserAgent("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"),
		chromedp.UserDataDir(profileDir),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.WindowSize(1440, 900),
	)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	taskCtx, cancelTask := chromedp.NewContext(allocCtx)
	session := &webDataSourceSession{
		taskCtx: taskCtx,
		cancel: func() {
			cancelTask()
			cancelAlloc()
		},
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "访问 https://www.coinglass.com/zh/pro/futures/LiquidationMap", func() (string, error) {
		err := chromedp.Run(session.taskCtx,
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, err := page.AddScriptToEvaluateOnNewDocument(webDataSourceHookJS).Do(ctx)
				return err
			}),
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, _, _, err := page.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap").Do(ctx)
				return err
			}),
		)
		return "页面已打开", err
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "注入页面数据抓取钩子", func() (string, error) {
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceHookJS, nil))
		return "hook 已注入", err
	}); err != nil {
		session.close()
		return nil, err
	}

	var sectionInfo struct {
		TitleText    string `json:"titleText"`
		InputValue   string `json:"inputValue"`
		Placeholder  string `json:"placeholder"`
		PeriodText   string `json:"periodText"`
		CanvasDomID  string `json:"canvasDomId"`
		CanvasWidth  int    `json:"canvasWidth"`
		CanvasHeight int    `json:"canvasHeight"`
	}
	if err := m.runLoggedStep(session.taskCtx, progress, "找到 h1 比特币交易所清算地图", func() (string, error) {
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
				const text = (h.textContent || '').trim();
				return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
			});
			if (!title) return null;
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				const periodBtn = container.querySelector('button.MuiSelect-button');
				const canvas = container.querySelector('canvas');
				if (input && periodBtn && canvas) {
					return {
						titleText: (title.textContent || '').trim(),
						inputValue: input.value || '',
						placeholder: input.getAttribute('placeholder') || '',
						periodText: (periodBtn.textContent || '').trim(),
						canvasDomId: canvas.getAttribute('data-zr-dom-id') || '',
						canvasWidth: Number(canvas.width || 0),
						canvasHeight: Number(canvas.height || 0)
					};
				}
				container = container.parentElement;
			}
			return null;
		})()`, &sectionInfo)); err != nil {
			return "", err
		}
		if strings.TrimSpace(sectionInfo.TitleText) == "" {
			return "", errors.New("coinglass h1 not found")
		}
		return fmt.Sprintf("title=%q", sectionInfo.TitleText), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	var searchInputInfo struct {
		Found       bool   `json:"found"`
		ID          string `json:"id"`
		Value       string `json:"value"`
		Placeholder string `json:"placeholder"`
	}
	if err := m.runLoggedStep(session.taskCtx, progress, "找到 BTC 搜索输入框", func() (string, error) {
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
				const text = (h.textContent || '').trim();
				return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
			});
			if (!title) return {found:false, id:'', value:'', placeholder:''};
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				if (input) {
					return {
						found: (input.value || '').trim() === 'BTC',
						id: input.id || '',
						value: input.value || '',
						placeholder: input.getAttribute('placeholder') || ''
					};
				}
				container = container.parentElement;
			}
			return {found:false, id:'', value:'', placeholder:''};
		})()`, &searchInputInfo)); err != nil {
			return "", err
		}
		if !searchInputInfo.Found {
			return "", errors.New("coinglass BTC search input not found")
		}
		return fmt.Sprintf("id=%q value=%q placeholder=%q", searchInputInfo.ID, searchInputInfo.Value, searchInputInfo.Placeholder), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "打开 BTC 搜索下拉框", func() (string, error) {
		var ok bool
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
				const text = (h.textContent || '').trim();
				return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
			});
			if (!title) return false;
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				const root = input ? input.closest('.MuiAutocomplete-root') : null;
				const btn = root ? root.querySelector('button.MuiAutocomplete-popupIndicator, button[aria-label="Open"], button[title="Open"], button') : null;
				if (input && btn) {
					input.focus();
					for (const type of ['pointerdown','mousedown','mouseup','click']) {
						btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
					}
					return true;
				}
				container = container.parentElement;
			}
			return false;
		})()`, &ok)); err != nil {
			return "", err
		}
		if !ok {
			return "", errors.New("coinglass symbol selector not found")
		}
		return "BTC 下拉框已打开", nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "选择 ETH", func() (string, error) {
		var pickedOption string
		if err := chromedp.Run(session.taskCtx,
			chromedp.Evaluate(`(() => {
				const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
					const text = (h.textContent || '').trim();
					return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
				});
				if (!title) return false;
				let container = title.parentElement;
				for (let i = 0; i < 12 && container; i++) {
					const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
					if (input) {
						input.focus();
						return true;
					}
					container = container.parentElement;
				}
				return false;
			})()`, nil),
			chromedp.Sleep(500*time.Millisecond),
			chromedp.Evaluate(`(() => {
				const all = Array.from(document.querySelectorAll('[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"]'));
				const visible = all.filter(el => el.offsetParent !== null);
				const norm = s => String(s || '').trim().toUpperCase();
				const btcIdx = visible.findIndex(el => norm(el.textContent) === 'BTC');
				if (btcIdx >= 0 && visible[btcIdx + 1] && norm(visible[btcIdx + 1].textContent) === 'ETH') {
					visible[btcIdx + 1].click();
					return (visible[btcIdx + 1].textContent || '').trim();
				}
				const exact = visible.find(el => norm(el.textContent) === 'ETH');
				if (exact) {
					exact.click();
					return (exact.textContent || '').trim();
				}
				return '';
			})()`, &pickedOption),
		); err != nil {
			return "", err
		}
		if strings.TrimSpace(pickedOption) == "" {
			return "", errors.New("coinglass ETH option not found")
		}
		if strings.ToUpper(strings.TrimSpace(pickedOption)) != "ETH" {
			return "", fmt.Errorf("coinglass selected unexpected symbol %q", pickedOption)
		}
		return fmt.Sprintf("宸查€夋嫨 %q", pickedOption), nil
		var finalValue string
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
				const text = (h.textContent || '').trim();
				return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
			});
			if (!title) return '';
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				if (input) return (input.value || '').trim();
				container = container.parentElement;
			}
			return '';
		})()`, &finalValue)); err != nil {
			return "", err
		}
		if finalValue != "ETH" {
			return "", fmt.Errorf("coinglass selected unexpected symbol %q", finalValue)
		}
		return fmt.Sprintf("已选择 %q", pickedOption), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "找到清算地图 canvas", func() (string, error) {
		var periodInfo struct {
			Text      string `json:"text"`
			ClassName string `json:"className"`
		}
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
				const text = (h.textContent || '').trim();
				return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
			});
			if (!title) return null;
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const roots = Array.from(container.querySelectorAll('div.MuiSelect-root'));
				const periodRoot = roots.find(root => {
					const btn = root.querySelector('button.MuiSelect-button[role="combobox"]');
					return text === '1天' || text === '1D' || text === '1日';
				});
				if (periodBtn) {
					return {
						text: (periodBtn.textContent || '').trim(),
						className: periodBtn.className || ''
					};
				}
				container = container.parentElement;
			}
			return null;
		})()`, &periodInfo)); err != nil {
			return "", err
		}
		if strings.TrimSpace(periodInfo.Text) == "" {
			return "", errors.New("coinglass period button not found")
		}
		return fmt.Sprintf("text=%q class=%q", periodInfo.Text, periodInfo.ClassName), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	return session, nil
}

func (s *webDataSourceSession) close() {
	if s != nil {
		s.closeOnce.Do(func() {
			if s.taskCtx != nil {
				_ = chromedp.Cancel(s.taskCtx)
			}
			if s.cancel != nil {
				s.cancel()
			}
			if s.cleanup != nil {
				s.cleanup()
			}
		})
	}
}

func (m *WebDataSourceManager) newCaptureSessionV2(ctx context.Context, chromePath, profileDir string, progress *webDataSourceProgress) (*webDataSourceSession, error) {
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.Flag("headless", false),
		chromedp.UserAgent("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"),
		chromedp.UserDataDir(profileDir),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.WindowSize(1440, 900),
	)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	taskCtx, cancelTask := chromedp.NewContext(allocCtx)
	session := &webDataSourceSession{
		taskCtx: taskCtx,
		cancel: func() {
			cancelTask()
			cancelAlloc()
		},
	}

	findTargetTitleJS := `(() => {
		const isTargetText = text => {
			const value = String(text || '').replace(/\s+/g, '').trim();
			return value.includes('比特币交易所清算地图') && !value.includes('Hyperliquid');
		};
		const selectors = [
			'h1.MuiTypography-root',
			'h1',
			'[class*="MuiTypography-h1"]',
			'[class*="MuiTypography"]',
			'div',
			'span',
		];
		for (const selector of selectors) {
			const hit = Array.from(document.querySelectorAll(selector)).find(node => isTargetText(node.textContent || ''));
			if (hit) return hit;
		}
		return null;
	})()`

	if err := m.runLoggedStep(session.taskCtx, progress, "访问 https://www.coinglass.com/zh/pro/futures/LiquidationMap", func() (string, error) {
		err := chromedp.Run(session.taskCtx,
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, err := page.AddScriptToEvaluateOnNewDocument(webDataSourceHookJS).Do(ctx)
				return err
			}),
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, _, _, err := page.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap").Do(ctx)
				return err
			}),
		)
		return "页面已打开", err
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "注入页面数据抓取钩子", func() (string, error) {
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceHookJS, nil))
		return "hook 已注入", err
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "找到 h1 比特币交易所清算地图", func() (string, error) {
		var titleText string
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			return title ? String(title.textContent || '').trim() : '';
		})()`, &titleText))
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(titleText) == "" {
			return "", errors.New("coinglass h1 not found")
		}
		return fmt.Sprintf("title=%q", titleText), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "找到 BTC 搜索输入框", func() (string, error) {
		var inputInfo struct {
			ID    string `json:"id"`
			Value string `json:"value"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const panel = `+webDataSourceFindTargetPanelJS()+`;
			const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
			return {
				id: input ? (input.id || '') : '',
				value: input ? String(input.value || '').trim() : ''
			};
		})()`, &inputInfo))
		if err != nil {
			return "", err
		}
		if inputInfo.Value != "BTC" {
			return "", errors.New("coinglass BTC search input not found")
		}
		return fmt.Sprintf("id=%q value=%q", inputInfo.ID, inputInfo.Value), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "打开 BTC 搜索下拉框", func() (string, error) {
		var ok bool
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			if (!title) return false;
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				const root = input ? input.closest('.MuiAutocomplete-root') : null;
				const btn = root ? root.querySelector('button.MuiAutocomplete-popupIndicator, button[aria-label="Open"], button[title="Open"], button') : null;
				if (input && btn) {
					input.focus();
					for (const type of ['pointerdown','mousedown','mouseup','click']) {
						btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
					}
					return true;
				}
				container = container.parentElement;
			}
			return false;
		})()`, &ok))
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errors.New("coinglass symbol selector not found")
		}
		return "BTC 下拉框已打开", nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "选择 ETH", func() (string, error) {
		var picked struct {
			Text       string `json:"text"`
			InputValue string `json:"inputValue"`
		}
		err := chromedp.Run(session.taskCtx,
			chromedp.Evaluate(`(() => {
				const panel = `+webDataSourceFindTargetPanelJS()+`;
				const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
				if (!input) return false;
				input.focus();
				return true;
			})()`, nil),
			chromedp.Sleep(500*time.Millisecond),
			chromedp.Evaluate(`(() => {
				const all = Array.from(document.querySelectorAll('[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"]'));
				const visible = all.filter(el => el.offsetParent !== null);
				const norm = s => String(s || '').trim().toUpperCase();
				const btcIdx = visible.findIndex(el => norm(el.textContent) === 'BTC');
				if (btcIdx >= 0 && visible[btcIdx + 1] && norm(visible[btcIdx + 1].textContent) === 'ETH') {
					visible[btcIdx + 1].click();
					return String(visible[btcIdx + 1].textContent || '').trim();
				}
				const exact = visible.find(el => norm(el.textContent) === 'ETH');
				if (exact) {
					exact.click();
					return String(exact.textContent || '').trim();
				}
				return '';
			})()`, &picked),
			chromedp.Sleep(500*time.Millisecond),
			chromedp.Evaluate(`(() => {
				const panel = `+webDataSourceFindTargetPanelJS()+`;
				const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
				return {
					text: '',
					inputValue: input ? String(input.value || '').trim() : ''
				};
			})()`, &picked),
		)
		if err != nil {
			return "", err
		}
		if strings.ToUpper(strings.TrimSpace(picked.InputValue)) != "ETH" {
			return "", fmt.Errorf("coinglass selected unexpected symbol %q", picked.InputValue)
		}
		if strings.TrimSpace(picked.Text) == "" {
			picked.Text = picked.InputValue
		}
		return fmt.Sprintf("selected %q", picked.Text), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "找到 1天 周期下拉框", func() (string, error) {
		var periodInfo struct {
			Text      string `json:"text"`
			ClassName string `json:"className"`
			Value     string `json:"value"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			if (!title) return {text:'', className:'', value:''};
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const roots = Array.from(container.querySelectorAll('div.MuiSelect-root'));
				const hit = roots.find(root => {
					const btn = root.querySelector('button.MuiSelect-button[role="combobox"]');
					const hidden = root.querySelector('input[aria-hidden="true"]');
					if (!btn || !hidden) return false;
					const text = String(btn.textContent || '').trim();
					const value = String(hidden.value || hidden.getAttribute('value') || '').trim();
					return (text === '1天' || text === '1D' || text === '1日') && value === '1';
				});
				if (hit) {
					const btn = hit.querySelector('button.MuiSelect-button[role="combobox"]');
					const hidden = hit.querySelector('input[aria-hidden="true"]');
					return {
						text: btn ? String(btn.textContent || '').trim() : '',
						className: btn ? (btn.className || '') : '',
						value: hidden ? String(hidden.value || hidden.getAttribute('value') || '').trim() : ''
					};
				}
				container = container.parentElement;
			}
			return {text:'', className:'', value:''};
		})()`, &periodInfo))
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(periodInfo.Text) == "" || periodInfo.Value != "1" {
			return "", errors.New("coinglass period selector not found")
		}
		return fmt.Sprintf("text=%q value=%q class=%q", periodInfo.Text, periodInfo.Value, periodInfo.ClassName), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	return session, nil
}

func (m *WebDataSourceManager) newCaptureSessionV3(ctx context.Context, chromePath, profileDir string, progress *webDataSourceProgress) (*webDataSourceSession, error) {
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.Flag("headless", false),
		chromedp.UserAgent("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"),
		chromedp.UserDataDir(profileDir),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.WindowSize(1440, 900),
	)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	taskCtx, cancelTask := chromedp.NewContext(allocCtx)
	session := &webDataSourceSession{
		taskCtx: taskCtx,
		cancel: func() {
			cancelTask()
			cancelAlloc()
		},
	}

	findTargetTitleJS := `(() => {
		const headings = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1'));
		return headings.find(h => {
			const text = String(h.textContent || '').trim();
			return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
		}) || null;
	})()`

	if err := m.runLoggedStep(session.taskCtx, progress, "访问 https://www.coinglass.com/zh/pro/futures/LiquidationMap", func() (string, error) {
		err := chromedp.Run(session.taskCtx,
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, err := page.AddScriptToEvaluateOnNewDocument(webDataSourceHookJS).Do(ctx)
				return err
			}),
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, _, _, err := page.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap").Do(ctx)
				return err
			}),
		)
		return "页面已打开", err
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "注入页面数据抓取钩子", func() (string, error) {
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceHookJS, nil))
		return "hook 已注入", err
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "找到 h1 比特币交易所清算地图", func() (string, error) {
		var titleText string
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			return title ? String(title.textContent || '').trim() : '';
		})()`, &titleText))
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(titleText) == "" {
			return "", errors.New("coinglass h1 not found")
		}
		return fmt.Sprintf("title=%q", titleText), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "找到 BTC 搜索输入框", func() (string, error) {
		var inputInfo struct {
			ID    string `json:"id"`
			Value string `json:"value"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			if (!title) return {id:'', value:''};
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				if (input) return {id: input.id || '', value: String(input.value || '').trim()};
				container = container.parentElement;
			}
			return {id:'', value:''};
		})()`, &inputInfo))
		if err != nil {
			return "", err
		}
		if inputInfo.Value != "BTC" {
			return "", errors.New("coinglass BTC search input not found")
		}
		return fmt.Sprintf("id=%q value=%q", inputInfo.ID, inputInfo.Value), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "打开 BTC 搜索下拉框", func() (string, error) {
		var ok bool
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			if (!title) return false;
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				const root = input ? input.closest('.MuiAutocomplete-root') : null;
				const btn = root ? root.querySelector('button.MuiAutocomplete-popupIndicator, button[aria-label="Open"], button[title="Open"], button') : null;
				if (input && btn) {
					input.focus();
					for (const type of ['pointerdown','mousedown','mouseup','click']) {
						btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
					}
					return true;
				}
				container = container.parentElement;
			}
			return false;
		})()`, &ok))
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errors.New("coinglass symbol selector not found")
		}
		return "BTC 下拉框已打开", nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "选择 ETH", func() (string, error) {
		var picked string
		err := chromedp.Run(session.taskCtx,
			chromedp.Evaluate(`(() => {
				const title = `+findTargetTitleJS+`;
				if (!title) return false;
				let container = title.parentElement;
				for (let i = 0; i < 12 && container; i++) {
					const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
					if (input) { input.focus(); return true; }
					container = container.parentElement;
				}
				return false;
			})()`, nil),
			chromedp.Sleep(500*time.Millisecond),
			chromedp.Evaluate(`(() => {
				const all = Array.from(document.querySelectorAll('[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"]'));
				const visible = all.filter(el => el.offsetParent !== null);
				const norm = s => String(s || '').trim().toUpperCase();
				const btcIdx = visible.findIndex(el => norm(el.textContent) === 'BTC');
				if (btcIdx >= 0 && visible[btcIdx + 1] && norm(visible[btcIdx + 1].textContent) === 'ETH') {
					visible[btcIdx + 1].click();
					return String(visible[btcIdx + 1].textContent || '').trim();
				}
				const exact = visible.find(el => norm(el.textContent) === 'ETH');
				if (exact) {
					exact.click();
					return String(exact.textContent || '').trim();
				}
				return '';
			})()`, &picked),
		)
		if err != nil {
			return "", err
		}
		if strings.ToUpper(strings.TrimSpace(picked)) != "ETH" {
			return "", fmt.Errorf("coinglass selected unexpected symbol %q", picked)
		}
		return fmt.Sprintf("已选择 %q", picked), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "找到 1天 周期下拉框", func() (string, error) {
		var periodInfo struct {
			Text      string `json:"text"`
			ClassName string `json:"className"`
			Value     string `json:"value"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			if (!title) return {text:'', className:'', value:''};
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const roots = Array.from(container.querySelectorAll('div.MuiSelect-root'));
				const hit = roots.find(root => {
					const btn = root.querySelector('button.MuiSelect-button[role="combobox"]');
					const hidden = root.querySelector('input[aria-hidden="true"]');
					if (!btn || !hidden) return false;
					const text = String(btn.textContent || '').trim();
					const value = String(hidden.value || hidden.getAttribute('value') || '').trim();
					return (text === '1天' || text === '1D' || text === '1日') && value === '1';
				});
				if (!hit) return {text:'', className:'', value:''};
				const btn = hit.querySelector('button.MuiSelect-button[role="combobox"]');
				const hidden = hit.querySelector('input[aria-hidden="true"]');
				return {
					text: btn ? String(btn.textContent || '').trim() : '',
					className: btn ? (btn.className || '') : '',
					value: hidden ? String(hidden.value || hidden.getAttribute('value') || '').trim() : ''
				};
			}
			return {text:'', className:'', value:''};
		})()`, &periodInfo))
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(periodInfo.Text) == "" || periodInfo.Value != "1" {
			return "", errors.New("coinglass period selector not found")
		}
		return fmt.Sprintf("text=%q value=%q class=%q", periodInfo.Text, periodInfo.Value, periodInfo.ClassName), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	return session, nil
}

/*
func (m *WebDataSourceManager) newCaptureSessionV4(ctx context.Context, chromePath, profileDir string, progress *webDataSourceProgress) (*webDataSourceSession, error) {
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.Flag("headless", false),
		chromedp.UserAgent("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"),
		chromedp.UserDataDir(profileDir),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.WindowSize(1440, 900),
	)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	taskCtx, cancelTask := chromedp.NewContext(allocCtx)
	session := &webDataSourceSession{
		taskCtx: taskCtx,
		cancel: func() {
			cancelTask()
			cancelAlloc()
		},
	}

	findTargetTitleJS := `(() => {
		const headings = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1'));
		return headings.find(h => {
			const text = String(h.textContent || '').trim();
			return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
		}) || null;
	})()`

	if err := m.runLoggedStep(session.taskCtx, progress, "访问 https://www.coinglass.com/zh/pro/futures/LiquidationMap", func() (string, error) {
		err := chromedp.Run(session.taskCtx,
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, err := page.AddScriptToEvaluateOnNewDocument(webDataSourceHookJS).Do(ctx)
				return err
			}),
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, _, _, err := page.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap").Do(ctx)
				return err
			}),
		)
		return "页面已打开", err
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "注入页面数据抓取钩子", func() (string, error) {
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceHookJS, nil))
		return "hook 已注入", err
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "找到 BTC 搜索输入框", func() (string, error) {
		var inputInfo struct {
			ID    string `json:"id"`
			Value string `json:"value"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			if (!title) return {id:'', value:''};
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				if (input) return {id: input.id || '', value: String(input.value || '').trim()};
				container = container.parentElement;
			}
			return {id:'', value:''};
		})()`, &inputInfo))
		if err != nil {
			return "", err
		}
		if inputInfo.Value != "BTC" {
			return "", errors.New("coinglass BTC search input not found")
		}
		return fmt.Sprintf("id=%q value=%q", inputInfo.ID, inputInfo.Value), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "打开 BTC 搜索下拉框", func() (string, error) {
		var ok bool
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = `+findTargetTitleJS+`;
			if (!title) return false;
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
				const root = input ? input.closest('.MuiAutocomplete-root') : null;
				const btn = root ? root.querySelector('button.MuiAutocomplete-popupIndicator, button[aria-label="Open"], button[title="Open"], button') : null;
				if (input && btn) {
					input.focus();
					for (const type of ['pointerdown','mousedown','mouseup','click']) {
						btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
					}
					return true;
				}
				container = container.parentElement;
			}
			return false;
		})()`, &ok))
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errors.New("coinglass symbol selector not found")
		}
		return "BTC 下拉框已打开", nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "选择 ETH", func() (string, error) {
		var picked string
		err := chromedp.Run(session.taskCtx,
			chromedp.Evaluate(`(() => {
				const title = `+findTargetTitleJS+`;
				if (!title) return false;
				let container = title.parentElement;
				for (let i = 0; i < 12 && container; i++) {
					const input = container.querySelector('input.MuiAutocomplete-input[role="combobox"]');
					if (input) { input.focus(); return true; }
					container = container.parentElement;
				}
				return false;
			})()`, nil),
			chromedp.Sleep(500*time.Millisecond),
			chromedp.Evaluate(`(() => {
				const all = Array.from(document.querySelectorAll('[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"]'));
				const visible = all.filter(el => el.offsetParent !== null);
				const norm = s => String(s || '').trim().toUpperCase();
				const btcIdx = visible.findIndex(el => norm(el.textContent) === 'BTC');
				if (btcIdx >= 0 && visible[btcIdx + 1] && norm(visible[btcIdx + 1].textContent) === 'ETH') {
					visible[btcIdx + 1].click();
					return String(visible[btcIdx + 1].textContent || '').trim();
				}
				const exact = visible.find(el => norm(el.textContent) === 'ETH');
				if (exact) {
					exact.click();
					return String(exact.textContent || '').trim();
				}
				return '';
			})()`, &picked),
		)
		if err != nil {
			return "", err
		}
		if strings.ToUpper(strings.TrimSpace(picked)) != "ETH" {
			return "", fmt.Errorf("coinglass selected unexpected symbol %q", picked)
		}
		return fmt.Sprintf("已选择 %q", picked), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "抓取 zr_0 canvas", func() (string, error) {
	if err := m.runLoggedStep(session.taskCtx, progress, "选择 1天", func() (string, error) {
		var picked string
		err := chromedp.Run(session.taskCtx,
			chromedp.Evaluate(`(() => {
				const headings = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1'));
				const title = headings.find(h => {
					const text = String(h.textContent || '').trim();
					return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
				});
				if (!title) return false;
				let container = title.parentElement;
				for (let i = 0; i < 12 && container; i++) {
					const roots = Array.from(container.querySelectorAll('div.MuiSelect-root'));
					const hit = roots.find(root => {
						const btn = root.querySelector('button.MuiSelect-button[role="combobox"]');
						const hidden = root.querySelector('input[aria-hidden="true"]');
						if (!btn || !hidden) return false;
						const text = String(btn.textContent || '').trim();
						const value = String(hidden.value || hidden.getAttribute('value') || '').trim();
						const validText = ['1天', '7天', '30天', '1D', '7D', '30D', '1日', '7日', '30日'].includes(text);
						const validValue = ['1', '7', '30'].includes(value);
						return validText && validValue;
					});
					const btn = hit ? hit.querySelector('button.MuiSelect-button[role="combobox"]') : null;
					if (btn) {
						for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
							btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
						}
						return true;
					}
					container = container.parentElement;
				}
				return false;
			})()`, nil),
			chromedp.Sleep(300*time.Millisecond),
			chromedp.Evaluate(`(() => {
				const optionSel = '[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"], li[class*="MenuItem"], [data-value]';
				const all = Array.from(document.querySelectorAll(optionSel)).filter(el => el.offsetParent !== null);
				const norm = s => String(s || '').replace(/\s+/g, '').toLowerCase();
				const hit = all.find(el => {
					const text = norm(el.textContent);
					const value = norm(el.getAttribute('data-value') || el.getAttribute('value') || '');
					return text === '1天' || text === '1d' || text === '1日' || value === '1';
				});
				if (!hit) return '';
				hit.click();
				return String(hit.textContent || '').trim();
			})()`, &picked),
		)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(picked) == "" {
			return "", errors.New("coinglass 1d option not found")
		}
		return fmt.Sprintf("已选中 %q", picked), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "点击刷新", func() (string, error) {
		var clicked bool
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const svgs = Array.from(document.querySelectorAll('svg'));
			const refreshSvg = svgs.find(svg => {
				const polylines = Array.from(svg.querySelectorAll('polyline')).map(node => String(node.getAttribute('points') || '').trim());
				return polylines.includes('1 4 1 10 7 10') && polylines.includes('23 20 23 14 17 14') && !!svg.querySelector('path');
			});
			if (!refreshSvg) return false;
			const target = refreshSvg.closest('button') || refreshSvg.parentElement;
			if (!target) return false;
			target.scrollIntoView({block:'center', inline:'center'});
			for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
				target.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
			}
			return true;
		})()`, &clicked))
		if err != nil {
			return "", err
		}
		if !clicked {
			return "", errors.New("coinglass refresh button not found")
		}
		return "已点击刷新按钮", nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "抓取图表", func() (string, error) {
		var chartInfo struct {
			RootClass   string `json:"rootClass"`
			ReactClass  string `json:"reactClass"`
			DomID       string `json:"domId"`
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			HasProgress bool   `json:"hasProgress"`
			HasOverlay  bool   `json:"hasOverlay"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const canvas = document.querySelector('canvas[data-zr-dom-id="zr_0"]');
			const reactRoot = canvas ? canvas.closest('.echarts-for-react') : null;
			const chartRoot = reactRoot ? reactRoot.closest('div.MuiBox-root') : null;
			const progressbar = chartRoot ? chartRoot.querySelector('[role="progressbar"]') : null;
			const overlay = chartRoot ? Array.from(chartRoot.querySelectorAll('div')).find(node => {
				const style = String(node.getAttribute('style') || '');
				return style.includes('backdrop-filter:blur(8px)') || style.includes('background-color:var(--joy-palette-background-backdrop)');
			}) : null;
			return {
				rootClass: chartRoot ? String(chartRoot.className || '') : '',
				reactClass: reactRoot ? String(reactRoot.className || '') : '',
				domId: canvas ? (canvas.getAttribute('data-zr-dom-id') || '') : '',
				width: canvas ? Number(canvas.width || 0) : 0,
				height: canvas ? Number(canvas.height || 0) : 0,
				hasProgress: !!progressbar,
				hasOverlay: !!overlay
			};
		})()`, &chartInfo))
		if err != nil {
			return "", err
		}
		if chartInfo.DomID != "zr_0" || chartInfo.Width <= 0 || chartInfo.Height <= 0 || strings.TrimSpace(chartInfo.ReactClass) == "" {
			return "", errors.New("coinglass chart not found")
		}
		return fmt.Sprintf("chart=%q react=%q data-zr-dom-id=%q size=%dx%d progress=%t overlay=%t", chartInfo.RootClass, chartInfo.ReactClass, chartInfo.DomID, chartInfo.Width, chartInfo.Height, chartInfo.HasProgress, chartInfo.HasOverlay), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	return session, nil
}

*/

func (m *WebDataSourceManager) newCaptureSessionV4(ctx context.Context, chromePath, profileDir string, progress *webDataSourceProgress, runOpts webDataSourceRunOptions) (*webDataSourceSession, error) {
	symbol := normalizeWebDataSourceSymbol(runOpts.symbol)
	targetSymbolJS := strconv.Quote(symbol)
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	opts := webDataSourceChromeOptions(chromePath, profileDir, runOpts.background)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	taskCtx, cancelTask := chromedp.NewContext(allocCtx)
	session := &webDataSourceSession{
		taskCtx: taskCtx,
		cancel: func() {
			cancelTask()
			cancelAlloc()
		},
	}

	if runOpts.background {
		detail := "browser launched in server background mode"
		if err := minimizeBrowserWindow(session.taskCtx); err != nil {
			detail += fmt.Sprintf(" | minimize skipped: %v", err)
		} else {
			detail += " | minimized"
		}
		m.appendStepLog("Launch Chrome Window", "success", detail)
	} else {
		m.appendStepLog("Launch Chrome Window", "success", "browser launched in visible mode")
	}

	findTargetPanelJS := webDataSourceFindTargetPanelJS()
	findPeriodRootJS := webDataSourceFindPeriodRootJS(findTargetPanelJS)

	if err := m.runLoggedStep(session.taskCtx, progress, "Open Coinglass Liquidation Map", func() (string, error) {
		err := chromedp.Run(session.taskCtx,
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, err := page.AddScriptToEvaluateOnNewDocument(webDataSourceHookJS).Do(ctx)
				return err
			}),
			chromedp.ActionFunc(func(ctx context.Context) error {
				_, _, _, err := page.Navigate("https://www.coinglass.com/zh/pro/futures/LiquidationMap").Do(ctx)
				return err
			}),
		)
		if err != nil {
			return "", err
		}

		deadline := time.Now().Add(25 * time.Second)
		if ctxDeadline, ok := session.taskCtx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		for {
			var panelInfo struct {
				InputValue  string `json:"inputValue"`
				PeriodValue string `json:"periodValue"`
				HasChart    bool   `json:"hasChart"`
			}
			err = chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
				const panel = `+findTargetPanelJS+`;
				const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
				const periodRoot = `+findPeriodRootJS+`;
				const hidden = periodRoot ? periodRoot.querySelector('input[aria-hidden="true"]') : null;
				return {
					inputValue: input ? String(input.value || '').trim() : '',
					periodValue: hidden ? String(hidden.value || hidden.getAttribute('value') || '').trim() : '',
					hasChart: !!(panel && panel.querySelector('.echarts-for-react'))
				};
			})()`, &panelInfo))
			if err == nil && strings.TrimSpace(panelInfo.InputValue) != "" && panelInfo.PeriodValue != "" && panelInfo.HasChart {
				return fmt.Sprintf("symbol=%q period=%q chart=%t", panelInfo.InputValue, panelInfo.PeriodValue, panelInfo.HasChart), nil
			}
			if time.Now().After(deadline) {
				break
			}
			if err := sleepWithContext(session.taskCtx, 500*time.Millisecond); err != nil {
				return "", err
			}
		}
		return "", errors.New("coinglass target liquidation panel not found")
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "Inject payload hook", func() (string, error) {
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceHookJS, nil))
		return "hook injected", err
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "Locate symbol selector", func() (string, error) {
		var inputInfo struct {
			ID          string `json:"id"`
			Value       string `json:"value"`
			PeriodValue string `json:"periodValue"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const panel = `+findTargetPanelJS+`;
			const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
			const root = `+findPeriodRootJS+`;
			const hidden = root ? root.querySelector('input[aria-hidden="true"]') : null;
			return {
				id: input ? (input.id || '') : '',
				value: input ? String(input.value || '').trim() : '',
				periodValue: hidden ? String(hidden.value || hidden.getAttribute('value') || '').trim() : ''
			};
		})()`, &inputInfo))
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(inputInfo.Value) == "" {
			return "", errors.New("coinglass symbol input not found")
		}
		return fmt.Sprintf("id=%q value=%q period=%q", inputInfo.ID, inputInfo.Value, inputInfo.PeriodValue), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, "Open symbol selector", func() (string, error) {
		var opened struct {
			Opened      bool   `json:"opened"`
			Current     string `json:"current"`
			VisibleOpts int    `json:"visibleOpts"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const panel = `+findTargetPanelJS+`;
			const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
			const root = input ? input.closest('.MuiAutocomplete-root') : null;
			const buttons = root ? Array.from(root.querySelectorAll('button')).filter(btn => btn.offsetParent !== null) : [];
			const btn = buttons.find(btn => String(btn.className || '').includes('MuiAutocomplete-popupIndicator')) || buttons[0] || null;
			const isVisible = el => {
				if (!el) return false;
				const style = window.getComputedStyle(el);
				if (!style || style.display === 'none' || style.visibility === 'hidden' || Number(style.opacity || '1') === 0) return false;
				const rect = el.getBoundingClientRect();
				return rect.width > 0 && rect.height > 0;
			};
			if (!input) return {opened:false, current:'', visibleOpts:0};
			input.focus();
			const target = btn || input;
			for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
				target.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
			}
			input.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowDown', code:'ArrowDown', bubbles:true}));
			input.dispatchEvent(new KeyboardEvent('keyup', {key:'ArrowDown', code:'ArrowDown', bubbles:true}));
			const optionSel = '[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, .MuiAutocomplete-option, li[class*="Option"], li[class*="option"], li[id*="-option-"]';
			const visibleOpts = Array.from(document.querySelectorAll(optionSel)).filter(isVisible).length;
			return {
				opened: true,
				current: String(input.value || '').trim(),
				visibleOpts
			};
		})()`, &opened))
		if err != nil {
			return "", err
		}
		if !opened.Opened {
			return "", errors.New("coinglass symbol selector not found")
		}
		return fmt.Sprintf("current=%q visibleOptions=%d", opened.Current, opened.VisibleOpts), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, fmt.Sprintf("Select %s", symbol), func() (string, error) {
		var inputReady bool
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
				const panel = `+findTargetPanelJS+`;
				const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
				if (!input) return false;
				input.scrollIntoView({block:'center', inline:'center'});
				input.focus();
				input.select();
				const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value').set;
				if (setter) setter.call(input, '');
				else input.value = '';
				input.dispatchEvent(new Event('input', {bubbles:true}));
				input.dispatchEvent(new Event('change', {bubbles:true}));
				return true;
			})()`, &inputReady))
		if err != nil {
			return "", err
		}
		if !inputReady {
			return "", errors.New("coinglass symbol input not found")
		}
		err = chromedp.Run(session.taskCtx,
			chromedp.Evaluate(`(() => {
				const panel = `+findTargetPanelJS+`;
				const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
				if (!input) return false;
				input.focus();
				const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value').set;
				if (setter) setter.call(input, '');
				else input.value = '';
				input.dispatchEvent(new InputEvent('input', {bubbles:true, inputType:'deleteContentBackward', data:null}));
				input.dispatchEvent(new Event('change', {bubbles:true}));
				if (setter) setter.call(input, `+targetSymbolJS+`);
				else input.value = `+targetSymbolJS+`;
				input.dispatchEvent(new InputEvent('input', {bubbles:true, inputType:'insertText', data:`+targetSymbolJS+`}));
				input.dispatchEvent(new Event('change', {bubbles:true}));
				input.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowDown', code:'ArrowDown', bubbles:true}));
				input.dispatchEvent(new KeyboardEvent('keyup', {key:'ArrowDown', code:'ArrowDown', bubbles:true}));
				return true;
			})()`, &inputReady),
			chromedp.Sleep(900*time.Millisecond),
		)
		if err != nil {
			return "", err
		}
		var picked struct {
			PickedText     string `json:"pickedText"`
			InputValue     string `json:"inputValue"`
			VisibleOptions int    `json:"visibleOptions"`
			Debug          string `json:"debug"`
		}
		selectedTarget := false
		deadline := time.Now().Add(10 * time.Second)
		for {
			err = chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
				const panel = `+findTargetPanelJS+`;
				const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
				const root = input ? input.closest('.MuiAutocomplete-root') : null;
				const optionSel = '[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, .MuiAutocomplete-option, li[class*="Option"], li[class*="option"], li[id*="-option-"]';
				const isVisible = el => {
					if (!el) return false;
					const style = window.getComputedStyle(el);
					if (!style || style.display === 'none' || style.visibility === 'hidden' || Number(style.opacity || '1') === 0) return false;
					const rect = el.getBoundingClientRect();
					return rect.width > 0 && rect.height > 0;
				};
				const norm = s => String(s || '').trim().toUpperCase();
				const compact = s => norm(s).replace(/[^A-Z0-9]/g, '');
				const tokens = s => norm(s).split(/[^A-Z0-9/-]+/).filter(Boolean);
				const hasSymbol = (s, base) => tokens(s).some(token => token === base || token.replace(/[/-]/g, '') === base + 'USDT');
				const targetSymbol = `+targetSymbolJS+`;
				const targetPair = targetSymbol + 'USDT';
				const isTarget = s => {
					const up = norm(s);
					return !!up && (up === targetSymbol || compact(s) === targetPair || hasSymbol(s, targetSymbol));
				};
				const score = s => {
					const up = norm(s);
					const cmp = compact(s);
					if (!isTarget(s)) return 0;
					if (cmp === targetPair || tokens(s).some(token => token.replace(/[/-]/g, '') === targetPair)) return 4;
					if (up === targetSymbol) return 3;
					if (cmp.includes(targetPair)) return 2;
					return 1;
				};
				const collectVisible = () => {
					const popupId = input ? String(input.getAttribute('aria-controls') || '').trim() : '';
					const popupRoot = popupId ? document.getElementById(popupId) : null;
					const pool = popupRoot ? Array.from(popupRoot.querySelectorAll(optionSel)) : Array.from(document.querySelectorAll(optionSel));
					return {popupId, visible: pool.filter(isVisible)};
				};
				let collected = collectVisible();
				let popupId = collected.popupId;
				let visible = collected.visible;
				if (input && visible.length === 0) {
					input.focus();
					const buttons = root ? Array.from(root.querySelectorAll('button')).filter(isVisible) : [];
					const btn = buttons.find(btn => String(btn.className || '').includes('MuiAutocomplete-popupIndicator')) || buttons[0] || null;
					const target = btn || input;
					for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
						target.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
					}
					input.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowDown', code:'ArrowDown', bubbles:true}));
					input.dispatchEvent(new KeyboardEvent('keyup', {key:'ArrowDown', code:'ArrowDown', bubbles:true}));
					collected = collectVisible();
					popupId = collected.popupId;
					visible = collected.visible;
				}
				const candidates = visible.map(el => ({
					el,
					rawText: String(el.textContent || '').trim(),
					value: String(el.getAttribute('data-value') || el.getAttribute('value') || '').trim()
				})).map(item => ({
					...item,
					score: Math.max(score(item.rawText), score(item.value))
				})).filter(item => item.score > 0).sort((a, b) => b.score - a.score);
				let hit = candidates.length ? candidates[0].el : null;
				let pickedText = candidates.length ? (candidates[0].rawText || candidates[0].value || '') : '';
				if (hit) {
					hit.scrollIntoView({block:'nearest'});
					for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
						hit.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
					}
				} else if (input) {
					input.focus();
					input.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowDown', code:'ArrowDown', bubbles:true}));
					input.dispatchEvent(new KeyboardEvent('keyup', {key:'ArrowDown', code:'ArrowDown', bubbles:true}));
					input.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', code:'Enter', bubbles:true}));
					input.dispatchEvent(new KeyboardEvent('keyup', {key:'Enter', code:'Enter', bubbles:true}));
				}
				const debug = 'popup=' + (popupId || '(none)') + ' options=' + visible.slice(0, 8).map(el => String(el.textContent || '').trim()).filter(Boolean).join(' | ');
				return {
					pickedText,
					inputValue: input ? String(input.value || '').trim() : '',
					visibleOptions: visible.length,
					debug
				};
			})()`, &picked))
			if err != nil {
				return "", err
			}
			if isCoinglassSymbolValue(picked.PickedText, symbol) {
				selectedTarget = true
			}
			currentValue := strings.TrimSpace(picked.InputValue)
			if isCoinglassSymbolValue(currentValue, symbol) && (selectedTarget || !strings.EqualFold(currentValue, symbol)) {
				break
			}
			if time.Now().After(deadline) {
				break
			}
			if err := sleepWithContext(session.taskCtx, 250*time.Millisecond); err != nil {
				return "", err
			}
		}
		finalValue := strings.TrimSpace(picked.InputValue)
		verifyDeadline := time.Now().Add(4 * time.Second)
		for !(isCoinglassSymbolValue(finalValue, symbol) && (selectedTarget || !strings.EqualFold(finalValue, symbol))) && time.Now().Before(verifyDeadline) {
			if err := sleepWithContext(session.taskCtx, 200*time.Millisecond); err != nil {
				return "", err
			}
			err = chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
				const panel = `+findTargetPanelJS+`;
				const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
				return input ? String(input.value || '').trim() : '';
			})()`, &finalValue))
			if err != nil {
				return "", err
			}
		}
		if !(isCoinglassSymbolValue(finalValue, symbol) && (selectedTarget || !strings.EqualFold(finalValue, symbol))) {
			detail := strings.TrimSpace(picked.Debug)
			if detail == "" {
				detail = fmt.Sprintf("visibleOptions=%d", picked.VisibleOptions)
			}
			return "", fmt.Errorf("coinglass selected unexpected %s symbol %q | %s", symbol, finalValue, detail)
		}
		return fmt.Sprintf("picked=%q current=%q", picked.PickedText, finalValue), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, fmt.Sprintf("Verify %s liquidation chart", symbol), func() (string, error) {
		var chartInfo struct {
			InputValue  string `json:"inputValue"`
			PeriodValue string `json:"periodValue"`
			ChartClass  string `json:"chartClass"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const panel = `+findTargetPanelJS+`;
			const input = panel ? panel.querySelector('input.MuiAutocomplete-input[role="combobox"]') : null;
			const root = `+findPeriodRootJS+`;
			const hidden = root ? root.querySelector('input[aria-hidden="true"]') : null;
			const chart = panel ? panel.querySelector('.echarts-for-react') : null;
			return {
				inputValue: input ? String(input.value || '').trim() : '',
				periodValue: hidden ? String(hidden.value || hidden.getAttribute('value') || '').trim() : '',
				chartClass: chart ? String(chart.className || '').trim() : ''
			};
		})()`, &chartInfo))
		if err != nil {
			return "", err
		}
		if !isCoinglassSymbolValue(chartInfo.InputValue, symbol) || strings.TrimSpace(chartInfo.PeriodValue) == "" || strings.TrimSpace(chartInfo.ChartClass) == "" {
			return "", fmt.Errorf("coinglass %s chart panel not ready", symbol)
		}
		return fmt.Sprintf("symbol=%q period=%q chart=%q", chartInfo.InputValue, chartInfo.PeriodValue, chartInfo.ChartClass), nil
	}); err != nil {
		session.close()
		return nil, err
	}

	return session, nil
}

func (m *WebDataSourceManager) captureWindowV2(session *webDataSourceSession, progress *webDataSourceProgress, days int) (map[string]any, capturedPayloadMeta, error) {
	label := map[int]string{1: "1 day", 7: "7 day", 30: "30 day"}[days]
	if label == "" {
		label = fmt.Sprintf("%d day", days)
	}

	findTargetPanelJS := webDataSourceFindTargetPanelJS()
	findPeriodRootJS := webDataSourceFindPeriodRootJS(findTargetPanelJS)
	dayValue := strconv.Itoa(days)

	if err := m.runLoggedStep(session.taskCtx, progress, fmt.Sprintf("Open period selector for %s", label), func() (string, error) {
		var buttonInfo struct {
			Opened bool   `json:"opened"`
			Text   string `json:"text"`
			Value  string `json:"value"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const root = `+findPeriodRootJS+`;
			const button = root ? root.querySelector('button[role="combobox"]') : null;
			const hidden = root ? root.querySelector('input[aria-hidden="true"]') : null;
			if (!button || !hidden) return {opened:false, text:'', value:''};
			button.scrollIntoView({block:'center', inline:'center'});
			for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
				button.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
			}
			return {
				opened: true,
				text: String(button.textContent || '').trim(),
				value: String(hidden.value || hidden.getAttribute('value') || '').trim()
			};
		})()`, &buttonInfo))
		if err != nil {
			return "", err
		}
		if !buttonInfo.Opened {
			return "", errors.New("coinglass window selector not found")
		}
		return fmt.Sprintf("current=%q value=%q", buttonInfo.Text, buttonInfo.Value), nil
	}); err != nil {
		return nil, capturedPayloadMeta{}, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, fmt.Sprintf("Select %s", label), func() (string, error) {
		if err := sleepWithContext(session.taskCtx, 250*time.Millisecond); err != nil {
			return "", err
		}
		{
			var picked struct {
				Selected bool   `json:"selected"`
				Text     string `json:"text"`
				Value    string `json:"value"`
				Debug    string `json:"debug"`
			}
			err := chromedp.Run(session.taskCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			const norm = s => String(s || '').replace(/\s+/g, '').toLowerCase();
			const isVisible = el => {
				if (!el) return false;
				const style = window.getComputedStyle(el);
				if (!style || style.display === 'none' || style.visibility === 'hidden' || Number(style.opacity || '1') === 0) return false;
				const rect = el.getBoundingClientRect();
				return rect.width > 0 && rect.height > 0;
			};
			const dayNum = %q;
			const wants = new Set([norm(%q), dayNum, dayNum + 'd', dayNum + 'day', dayNum + 'days', dayNum + 'day(s)', dayNum + ' day', dayNum + '\u5929', dayNum + '\u65e5']);
			const root = `+findPeriodRootJS+`;
			const hidden = root ? root.querySelector('input[aria-hidden="true"]') : null;
			const button = root ? root.querySelector('button[role="combobox"]') : null;
			const currentValue = String(hidden ? (hidden.value || hidden.getAttribute('value') || '') : '').trim();
			const currentText = norm(button ? button.textContent : '');
			if (currentValue === dayNum || wants.has(currentText)) {
				return {selected:true, text:button ? String(button.textContent || '').trim() : '', value:currentValue, debug:'already selected'};
			}
			const optionSel = '[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"], li[class*="MenuItem"], [data-value], button';
			const popupId = button ? String(button.getAttribute('aria-controls') || '').trim() : '';
			const popupRoot = popupId ? document.getElementById(popupId) : null;
			const pool = popupRoot ? Array.from(popupRoot.querySelectorAll(optionSel)) : Array.from(document.querySelectorAll(optionSel));
			const candidates = pool.filter(isVisible).map(el => ({
				el,
				text: norm(el.textContent),
				rawText: String(el.textContent || '').trim(),
				value: norm(el.getAttribute('data-value') || el.getAttribute('value') || '')
			}));
			let hit = candidates.find(item => wants.has(item.text) || wants.has(item.value));
			if (!hit) {
				hit = candidates.find(item => {
					const digits = item.text.replace(/[^0-9]/g, '');
					return item.value === dayNum || digits === dayNum || (item.text.includes(dayNum) && (item.text.includes('day') || item.text.includes('\u5929') || item.text.includes('\u65e5')));
				});
			}
			const debug = 'popup=' + (popupId || '(none)') + ' options=' + candidates.slice(0, 8).map(item => item.rawText || item.value || '(blank)').join(' | ');
			if (!hit && button && ['1', '7', '30'].includes(currentValue) && ['1', '7', '30'].includes(dayNum)) {
				const order = ['1', '7', '30'];
				const fromIdx = order.indexOf(currentValue);
				const toIdx = order.indexOf(dayNum);
				if (fromIdx >= 0 && toIdx >= 0 && fromIdx !== toIdx) {
					button.focus();
					for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
						button.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
					}
					const key = toIdx > fromIdx ? 'ArrowDown' : 'ArrowUp';
					for (let i = 0; i < Math.abs(toIdx - fromIdx); i++) {
						button.dispatchEvent(new KeyboardEvent('keydown', {key, code:key, bubbles:true}));
						button.dispatchEvent(new KeyboardEvent('keyup', {key, code:key, bubbles:true}));
					}
					button.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', code:'Enter', bubbles:true}));
					button.dispatchEvent(new KeyboardEvent('keyup', {key:'Enter', code:'Enter', bubbles:true}));
					return {selected:true, text:'keyboard-fallback', value:dayNum, debug:debug + ' | keyboard=' + currentValue + '->' + dayNum};
				}
			}
			if (!hit) return {selected:false, text:'', value:'', debug};
			hit.el.scrollIntoView({block:'nearest'});
			for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
				hit.el.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
			}
			return {selected:true, text:hit.rawText, value:hit.value, debug};
		})()`, dayValue, label), &picked))
			if err != nil {
				return "", err
			}
			if !picked.Selected {
				detail := strings.TrimSpace(picked.Debug)
				if detail == "" {
					detail = "no visible popup options"
				}
				return "", fmt.Errorf("coinglass target window option not found: %s", detail)
			}
			var current struct {
				Text  string `json:"text"`
				Value string `json:"value"`
			}
			deadline := time.Now().Add(4 * time.Second)
			for {
				err = chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
				const root = `+findPeriodRootJS+`;
				const hidden = root ? root.querySelector('input[aria-hidden="true"]') : null;
				const button = root ? root.querySelector('button[role="combobox"]') : null;
				return {
					text: button ? String(button.textContent || '').trim() : '',
					value: hidden ? String(hidden.value || hidden.getAttribute('value') || '').trim() : ''
				};
			})()`, &current))
				if err != nil {
					return "", err
				}
				if current.Value == dayValue {
					return fmt.Sprintf("selected=%q current=%q value=%q", picked.Text, current.Text, current.Value), nil
				}
				if time.Now().After(deadline) {
					break
				}
				if err := sleepWithContext(session.taskCtx, 200*time.Millisecond); err != nil {
					return "", err
				}
			}
			return "", fmt.Errorf("coinglass period did not switch to %s", dayValue)
		}

		var optionTarget struct {
			Selected bool   `json:"selected"`
			Text     string `json:"text"`
			Value    string `json:"value"`
			Debug    string `json:"debug"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			const norm = s => String(s || '').replace(/\s+/g, '').toLowerCase();
			const isVisible = el => {
				if (!el) return false;
				const style = window.getComputedStyle(el);
				if (!style || style.display === 'none' || style.visibility === 'hidden' || Number(style.opacity || '1') === 0) return false;
				const rect = el.getBoundingClientRect();
				return rect.width > 0 && rect.height > 0;
			};
			const dayNum = %q;
			const wants = new Set([
				norm(%q),
				dayNum,
				dayNum + 'd',
				dayNum + ' day',
				dayNum + 'day',
				dayNum + 'days',
				dayNum + 'day(s)',
				dayNum + '\u5929',
				dayNum + '\u65e5'
			]);
			const root = `+findPeriodRootJS+`;
			const hidden = root ? root.querySelector('input[aria-hidden="true"]') : null;
			const button = root ? root.querySelector('button[role="combobox"]') : null;
			const currentValue = String(hidden ? (hidden.value || hidden.getAttribute('value') || '') : '').trim();
			const currentText = norm(button ? button.textContent : '');
			if (currentValue === dayNum || wants.has(currentText)) {
				return {
					selected: true,
					text: button ? String(button.textContent || '').trim() : '',
					value: currentValue,
					debug: 'already selected'
				};
			}
			const optionSel = '[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"], li[class*="MenuItem"], [data-value], button';
			const popupId = button ? String(button.getAttribute('aria-controls') || '').trim() : '';
			const popupRoot = popupId ? document.getElementById(popupId) : null;
			const pool = popupRoot ? Array.from(popupRoot.querySelectorAll(optionSel)) : Array.from(document.querySelectorAll(optionSel));
			const all = pool.filter(el => isVisible(el));
			const candidates = all.map(el => ({
				el,
				text: norm(el.textContent),
				rawText: String(el.textContent || '').trim(),
				value: norm(el.getAttribute('data-value') || el.getAttribute('value') || '')
			}));
			let hit = candidates.find(item => {
				const text = item.text;
				const value = item.value;
				return wants.has(text) || wants.has(value);
			});
			if (!hit) {
				hit = candidates.find(item => {
					const text = item.text;
					const value = item.value;
					const digits = text.replace(/[^0-9]/g, '');
					return value === dayNum || digits === dayNum || (text.includes(dayNum) && (text.includes('day') || text.includes('\u5929') || text.includes('\u65e5')));
				});
			}
			const debug = 'popup=' + (popupId || '(none)') + ' options=' + candidates.slice(0, 8).map(item => item.rawText || item.value || '(blank)').join(' | ');
			if (!hit) return {selected:false, text:'', value:'', debug};
			hit.el.scrollIntoView({block:'nearest'});
			for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
				hit.el.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
			}
			return {
				selected: true,
				text: hit.rawText,
				value: hit.value,
				debug
			};
		})()`, dayValue, label), &optionTarget))
		if err != nil {
			return "", err
		}
		if !optionTarget.Selected {
			detail := strings.TrimSpace(optionTarget.Debug)
			if detail == "" {
				detail = "no visible popup options"
			}
			return "", fmt.Errorf("coinglass target window option not found: %s", detail)
		}
		var current struct {
			Text  string `json:"text"`
			Value string `json:"value"`
		}
		deadline := time.Now().Add(4 * time.Second)
		for {
			err = chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
				const root = `+findPeriodRootJS+`;
				const hidden = root ? root.querySelector('input[aria-hidden="true"]') : null;
				const button = root ? root.querySelector('button[role="combobox"]') : null;
				return {
					text: button ? String(button.textContent || '').trim() : '',
					value: hidden ? String(hidden.value || hidden.getAttribute('value') || '').trim() : ''
				};
			})()`, &current))
			if err != nil {
				return "", err
			}
			if current.Value == dayValue {
				return fmt.Sprintf("selected=%q current=%q value=%q", optionTarget.Text, current.Text, current.Value), nil
			}
			if time.Now().After(deadline) {
				break
			}
			if err := sleepWithContext(session.taskCtx, 200*time.Millisecond); err != nil {
				return "", err
			}
		}
		return "", fmt.Errorf("coinglass period did not switch to %s", dayValue)
	}); err != nil {
		return nil, capturedPayloadMeta{}, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, fmt.Sprintf("Refresh %s chart", label), func() (string, error) {
		var refreshInfo struct {
			Clicked bool `json:"clicked"`
		}
		err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			window._liqData = null;
			window._liqLog = [];
			const isRefreshButton = btn => {
				if (!btn || btn.offsetParent === null) return false;
				const svg = btn.querySelector('svg');
				if (!svg) return false;
				const polylines = Array.from(svg.querySelectorAll('polyline')).map(node => String(node.getAttribute('points') || '').trim());
				return polylines.includes('1 4 1 10 7 10') && polylines.includes('23 20 23 14 17 14') && !!svg.querySelector('path');
			};
			const panel = `+findTargetPanelJS+`;
			const btn = panel ? Array.from(panel.querySelectorAll('button')).find(isRefreshButton) : null;
			if (!btn) return {clicked:false};
			btn.scrollIntoView({block:'center', inline:'center'});
			for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click']) {
				btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
			}
			return {clicked:true};
		})()`, &refreshInfo))
		if err != nil {
			return "", err
		}
		if !refreshInfo.Clicked {
			return "", errors.New("coinglass refresh button not found")
		}
		return "refresh clicked", nil
	}); err != nil {
		return nil, capturedPayloadMeta{}, err
	}
	progress.setAction(fmt.Sprintf("Wait for %s chart to render", label))
	m.appendStepLog("Wait for selected chart to render", "info", "wait 1s")
	if err := sleepWithContext(session.taskCtx, time.Second); err != nil {
		m.appendStepLog("Wait for selected chart to render", "failed", err.Error())
		return nil, capturedPayloadMeta{}, err
	}
	m.appendStepLog("Wait for selected chart to render", "success", "render wait complete")

	var payload map[string]any
	meta := capturedPayloadMeta{}
	if err := m.runLoggedStep(session.taskCtx, progress, fmt.Sprintf("Capture %s payload", label), func() (string, error) {
		deadline := webDataSourceCaptureDeadline(session.taskCtx, time.Now(), 8*time.Second)
		chartEligibleAt := time.Now().Add(2 * time.Second)
		// A single intercepted response may not contain every point in the rendered chart.
		// Let the ECharts fallback run before accepting the hook candidate.
		hookGrace := 3500 * time.Millisecond
		var fallbackPayload map[string]any
		fallbackMeta := capturedPayloadMeta{}
		fallbackPointCount := 0
		var fallbackReadyAt time.Time
		lastHookSignature := ""
		lastChartDebug := ""
		for time.Now().Before(deadline) {
			var hookData map[string]any
			if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqData`, &hookData)); err == nil && len(hookData) > 0 {
				points, rangeLow, rangeHigh := normalizeWebDataSourcePayload(hookData)
				var logs []any
				_ = chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqLog || []`, &logs))
				hookHits := len(logs)
				if len(points) > 0 {
					signature := fmt.Sprintf("%.2f|%.2f|%d|%d", rangeLow, rangeHigh, len(points), hookHits)
					if signature != lastHookSignature {
						lastHookSignature = signature
						fallbackReadyAt = time.Now().Add(hookGrace)
					}
					fallbackPayload = hookData
					fallbackPointCount = len(points)
					fallbackMeta = capturedPayloadMeta{
						RangeLow:  rangeLow,
						RangeHigh: rangeHigh,
						Source:    "hook",
						HookHits:  hookHits,
					}
					if !fallbackReadyAt.IsZero() && time.Now().After(fallbackReadyAt) {
						payload = fallbackPayload
						meta = fallbackMeta
						return fmt.Sprintf("source=%s hookHits=%d points=%d range=[%.2f, %.2f]", meta.Source, meta.HookHits, fallbackPointCount, meta.RangeLow, meta.RangeHigh), nil
					}
				}
			}

			if time.Now().After(chartEligibleAt) {
				var chartData map[string]any
				if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceExtractChartPayloadJS(findTargetPanelJS), &chartData)); err == nil && len(chartData) > 0 {
					chartPoints, chartRangeLow, chartRangeHigh := normalizeWebDataSourcePayload(chartData)
					if len(chartPoints) > 0 {
						payload = chartData
						meta = capturedPayloadMeta{
							RangeLow:  firstPositive(chartData, "rangeLow"),
							RangeHigh: firstPositive(chartData, "rangeHigh"),
							Source:    "chart",
						}
						if meta.RangeLow <= 0 {
							meta.RangeLow = chartRangeLow
						}
						if meta.RangeHigh <= 0 {
							meta.RangeHigh = chartRangeHigh
						}
						var logs []any
						_ = chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqLog || []`, &logs))
						meta.HookHits = len(logs)
						return fmt.Sprintf("source=%s hookHits=%d points=%d range=[%.2f, %.2f]", meta.Source, meta.HookHits, len(chartPoints), meta.RangeLow, meta.RangeHigh), nil
					}
					if debugInfo, ok := chartData["debug"]; ok {
						if rawDebug, err := json.Marshal(debugInfo); err == nil {
							lastChartDebug = compactConsoleLogText(string(rawDebug), 600)
						}
					}
				}
			}

			if err := sleepWithContext(session.taskCtx, 250*time.Millisecond); err != nil {
				return "", err
			}
		}
		if len(fallbackPayload) > 0 {
			payload = fallbackPayload
			meta = fallbackMeta
			return fmt.Sprintf("source=%s hookHits=%d points=%d range=[%.2f, %.2f]", meta.Source, meta.HookHits, fallbackPointCount, meta.RangeLow, meta.RangeHigh), nil
		}
		var logs []any
		_ = chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqLog || []`, &logs))
		detail := fmt.Sprintf("hookHits=%d", len(logs))
		if lastChartDebug != "" {
			detail += " chartDebug=" + lastChartDebug
		}
		return "", fmt.Errorf("timed out waiting for coinglass payload or chart data | %s", detail)
	}); err != nil {
		return nil, capturedPayloadMeta{}, err
	}
	var axes WebDataSourceChartAxes
	if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(webDataSourceExtractChartAxesJS(findTargetPanelJS), &axes)); err != nil {
		m.appendStepLog("Capture CoinGlass Y-axis scales", "failed", err.Error())
		return nil, meta, fmt.Errorf("read CoinGlass left/right Y-axis scales: %w", err)
	}
	if axes.Left == nil || axes.Right == nil || len(axes.Left.Ticks) == 0 || len(axes.Right.Ticks) == 0 {
		leftTicks, rightTicks := 0, 0
		if axes.Left != nil {
			leftTicks = len(axes.Left.Ticks)
		}
		if axes.Right != nil {
			rightTicks = len(axes.Right.Ticks)
		}
		detail := fmt.Sprintf("left=%d ticks right=%d ticks", leftTicks, rightTicks)
		m.appendStepLog("Capture CoinGlass Y-axis scales", "failed", detail)
		return nil, meta, fmt.Errorf("CoinGlass left/right Y-axis ticks unavailable: %s", detail)
	}
	payload["chart_axes"] = axes
	m.appendStepLog("Capture CoinGlass Y-axis scales", "success", fmt.Sprintf("left=%d ticks right=%d ticks", len(axes.Left.Ticks), len(axes.Right.Ticks)))
	payload["stack_by"] = "exchange"

	return payload, meta, nil
}

/*
func (m *WebDataSourceManager) captureWindow(session *webDataSourceSession, progress *webDataSourceProgress, days int) (map[string]any, capturedPayloadMeta, error) {
	label := map[int]string{1: "1 day", 7: "7 day", 30: "30 day"}[days]
	if label == "" {
		label = fmt.Sprintf("%d day", days)
	}

	var ok bool
	progress.setAction(fmt.Sprintf("打开周期下拉框，准备切换到 %s", label))
	js := fmt.Sprintf(`(() => {
		const btn = document.querySelectorAll('.MuiSelect-button')[%d];
		if (!btn) return false;
		for (const type of ['pointerdown','mousedown','mouseup','click']) btn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
		return true;
	})()`, session.btnIdx)
	if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(js, &ok), chromedp.Sleep(1200*time.Millisecond)); err != nil || !ok {
		return nil, capturedPayloadMeta{}, errors.New("coinglass window selector not found")
	}

	windowIdx := map[int]int{1: 0, 7: 1, 30: 2}[days]
	progress.setAction(fmt.Sprintf("选择 %s 周期", label))
	js = fmt.Sprintf(`(() => {
		const norm = s => String(s || '').replace(/\s+/g, '').toLowerCase();
		const want = norm(%q);
		const dayNum = String(%d);
		const wants = [want, dayNum + 'd', dayNum + 'day', dayNum + 'days'];
		const optionSel = '[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"], li[class*="MenuItem"], [data-value]';
		const all = Array.from(document.querySelectorAll(optionSel)).filter(el => el.offsetParent !== null);
		const candidates = all.map((el, i) => ({el, i, text: norm(el.textContent), value: norm(el.getAttribute('data-value') || el.getAttribute('value') || '')}));
		let hit = candidates.find(x => wants.includes(x.text) || wants.includes(x.value));
		if (!hit) hit = candidates.find(x => wants.some(w => x.text.includes(w) || x.value.includes(w)));
		if (!hit) hit = candidates.find(x => x.text === dayNum || x.value === dayNum);
		if (!hit && candidates[%d]) hit = candidates[%d];
		if (hit) { for (const type of ['pointerdown','mousedown','mouseup','click']) hit.el.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window})); return true; }
		return false;
	})()`, label, days, windowIdx, windowIdx)
	if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(js, &ok)); err != nil || !ok {
		return nil, capturedPayloadMeta{}, errors.New("coinglass target window option not found")
	}

	progress.setAction(fmt.Sprintf("%s 周期切换完成，等待 3 秒稳定", label))
	select {
	case <-session.taskCtx.Done():
		return nil, capturedPayloadMeta{}, session.taskCtx.Err()
	case <-time.After(3 * time.Second):
	}

	progress.setAction(fmt.Sprintf("点击刷新并等待 %s 周期数据", label))
	if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
		window._liqData = null;
		window._liqLog = [];
		const btns = Array.from(document.querySelectorAll('button')).filter(b => b.querySelector('svg') && b.textContent.trim() === '' && b.offsetParent !== null);
		if (btns.length) { btns[btns.length - 1].click(); return true; }
		return false;
	})()`, &ok)); err != nil || !ok {
		return nil, capturedPayloadMeta{}, errors.New("coinglass refresh button not found")
	}

	deadline := time.Now().Add((defaultWebDataSourceTimeoutSec - 2) * time.Second)
	if ctxDeadline, ok := session.taskCtx.Deadline(); ok {
		deadline = ctxDeadline.Add(-2 * time.Second)
	}
	if minDeadline := time.Now().Add(5 * time.Second); deadline.Before(minDeadline) {
		deadline = minDeadline
	}
	for time.Now().Before(deadline) {
		var data map[string]any
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqData`, &data)); err == nil && len(data) > 0 {
			meta := capturedPayloadMeta{
				RangeLow:  toFloatFromAny(data["rangeLow"]),
				RangeHigh: toFloatFromAny(data["rangeHigh"]),
			}
			var logs []any
			_ = chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqLog || []`, &logs))
			meta.HookHits = len(logs)
			return data, meta, nil
		}
		select {
		case <-session.taskCtx.Done():
			return nil, capturedPayloadMeta{}, session.taskCtx.Err()
		case <-time.After(1200 * time.Millisecond):
		}
	}
	return nil, capturedPayloadMeta{}, errors.New("timed out waiting for coinglass liqMapV2 payload")
}

*/

func (m *WebDataSourceManager) captureWindow(session *webDataSourceSession, progress *webDataSourceProgress, days int) (map[string]any, capturedPayloadMeta, error) {
	label := map[int]string{1: "1天", 7: "7天", 30: "30天"}[days]
	if label == "" {
		label = fmt.Sprintf("%d天", days)
	}

	if err := m.runLoggedStep(session.taskCtx, progress, fmt.Sprintf("打开周期下拉框（目标 %s）", label), func() (string, error) {
		var buttonText string
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
				const text = (h.textContent || '').trim();
				return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
			});
			if (!title) return '';
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const roots = Array.from(container.querySelectorAll('div.MuiSelect-root'));
				const hit = roots.find(root => {
					const btn = root.querySelector('button.MuiSelect-button[role="combobox"]');
					const hidden = root.querySelector('input[aria-hidden="true"]');
					if (!btn || !hidden) return false;
					const text = (btn.textContent || '').trim();
					const value = (hidden.value || hidden.getAttribute('value') || '').trim();
					return (text === '1天' || text === '1D' || text === '1日') && value === '1';
				});
				const button = hit ? hit.querySelector('button.MuiSelect-button[role="combobox"]') : null;
				if (button) {
					const text = (button.textContent || '').trim();
					for (const type of ['pointerdown','mousedown','mouseup','click']) {
						button.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
					}
					return text;
				}
				container = container.parentElement;
			}
			return '';
		})()`, &buttonText)); err != nil {
			return "", err
		}
		if strings.TrimSpace(buttonText) == "" {
			return "", errors.New("coinglass window selector not found")
		}
		return fmt.Sprintf("当前显示=%q", buttonText), nil
	}); err != nil {
		return nil, capturedPayloadMeta{}, err
	}

	if err := m.runLoggedStep(session.taskCtx, progress, fmt.Sprintf("选择 %s", label), func() (string, error) {
		var pickedText string
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			const norm = s => String(s || '').replace(/\s+/g, '').toLowerCase();
			const dayNum = %d;
			const wants = new Set([
				norm(%q),
				dayNum,
				dayNum + 'd',
				dayNum + ' day',
				dayNum + 'day',
				dayNum + 'days',
				dayNum + 'day(s)',
				dayNum + '\u5929',
				dayNum + '\u65e5'
			]);
			const optionSel = '[role="option"], [role="menuitem"], .MuiOption-root, .MuiMenuItem-root, li[class*="Option"], li[class*="option"], li[class*="MenuItem"], [data-value]';
			const all = Array.from(document.querySelectorAll(optionSel)).filter(el => el.offsetParent !== null);
			let hit = all.find(el => {
				const text = norm(el.textContent);
				const value = norm(el.getAttribute('data-value') || el.getAttribute('value') || '');
				return wants.has(text) || wants.has(value);
			});
			if (!hit) {
				hit = all.find(el => {
					const text = norm(el.textContent);
					const value = norm(el.getAttribute('data-value') || el.getAttribute('value') || '');
					return text.includes(String(dayNum)) || value.includes(String(dayNum));
				});
			}
			if (!hit) return '';
			hit.click();
			return (hit.textContent || '').trim();
		})()`, days, label), &pickedText)); err != nil {
			return "", err
		}
		if strings.TrimSpace(pickedText) == "" {
			return "", errors.New("coinglass target window option not found")
		}
		return fmt.Sprintf("已选中 %q", pickedText), nil
	}); err != nil {
		return nil, capturedPayloadMeta{}, err
	}

	var canvasInfo struct {
		DomID  string `json:"domId"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	}
	if err := m.runLoggedStep(session.taskCtx, progress, "抓取 canvas", func() (string, error) {
		var refreshOK bool
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`(() => {
			window._liqData = null;
			window._liqLog = [];
			const title = Array.from(document.querySelectorAll('h1.MuiTypography-root, h1')).find(h => {
				const text = (h.textContent || '').trim();
				return text === '比特币交易所清算地图' || (text.includes('比特币交易所清算地图') && !text.includes('Hyperliquid'));
			});
			if (!title) return {ok:false, domId:'', width:0, height:0};
			let container = title.parentElement;
			for (let i = 0; i < 12 && container; i++) {
				const canvas = container.querySelector('canvas');
				if (canvas) {
					const buttons = Array.from(container.querySelectorAll('button')).filter(btn => btn.offsetParent !== null);
					const refreshBtn = buttons.find(btn => {
						const text = (btn.textContent || '').trim();
						if (btn.closest('.MuiAutocomplete-root')) return false;
						if (btn.className && String(btn.className).includes('MuiSelect-button')) return false;
						return !!btn.querySelector('svg') && text === '';
					});
					if (refreshBtn) {
						for (const type of ['pointerdown','mousedown','mouseup','click']) {
							refreshBtn.dispatchEvent(new MouseEvent(type, {bubbles:true, cancelable:true, view:window}));
						}
						window._webdsCanvasMeta = {
							domId: canvas.getAttribute('data-zr-dom-id') || '',
							width: Number(canvas.width || 0),
							height: Number(canvas.height || 0)
						};
						return {ok:true, domId: window._webdsCanvasMeta.domId, width: window._webdsCanvasMeta.width, height: window._webdsCanvasMeta.height};
					}
				}
				container = container.parentElement;
			}
			return {ok:false, domId:'', width:0, height:0};
		})()`, &canvasInfo)); err != nil {
			return "", err
		}
		refreshOK = canvasInfo.Width > 0 && canvasInfo.Height > 0
		if !refreshOK {
			return "", errors.New("coinglass refresh button or canvas not found")
		}

		deadline := time.Now().Add((defaultWebDataSourceTimeoutSec - 2) * time.Second)
		if ctxDeadline, ok := session.taskCtx.Deadline(); ok {
			deadline = ctxDeadline.Add(-2 * time.Second)
		}
		if minDeadline := time.Now().Add(5 * time.Second); deadline.Before(minDeadline) {
			deadline = minDeadline
		}
		for time.Now().Before(deadline) {
			var data map[string]any
			if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqData`, &data)); err == nil && len(data) > 0 {
				return fmt.Sprintf("data-zr-dom-id=%q size=%dx%d", canvasInfo.DomID, canvasInfo.Width, canvasInfo.Height), nil
			}
			if err := sleepWithContext(session.taskCtx, 1200*time.Millisecond); err != nil {
				return "", err
			}
		}
		return "", errors.New("timed out waiting for coinglass liqMapV2 payload")
	}); err != nil {
		return nil, capturedPayloadMeta{}, err
	}

	deadline := time.Now().Add((defaultWebDataSourceTimeoutSec - 2) * time.Second)
	if ctxDeadline, ok := session.taskCtx.Deadline(); ok {
		deadline = ctxDeadline.Add(-2 * time.Second)
	}
	if minDeadline := time.Now().Add(5 * time.Second); deadline.Before(minDeadline) {
		deadline = minDeadline
	}
	for time.Now().Before(deadline) {
		var data map[string]any
		if err := chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqData`, &data)); err == nil && len(data) > 0 {
			meta := capturedPayloadMeta{
				RangeLow:  toFloatFromAny(data["rangeLow"]),
				RangeHigh: toFloatFromAny(data["rangeHigh"]),
			}
			var logs []any
			_ = chromedp.Run(session.taskCtx, chromedp.Evaluate(`window._liqLog || []`, &logs))
			meta.HookHits = len(logs)
			return data, meta, nil
		}
		if err := sleepWithContext(session.taskCtx, 300*time.Millisecond); err != nil {
			return nil, capturedPayloadMeta{}, err
		}
	}
	return nil, capturedPayloadMeta{}, errors.New("timed out waiting for coinglass liqMapV2 payload")
}

func toFloatFromAny(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	default:
		return 0
	}
}

func firstPositive(m map[string]any, keys ...string) float64 {
	for _, key := range keys {
		if v := toFloatFromAny(m[key]); v > 0 {
			return v
		}
	}
	return 0
}

func webDataSourcePayloadCurrentPrice(payload map[string]any, rangeLow, rangeHigh float64) float64 {
	currentPrice := firstPositive(payload, "lastPrice", "price", "currentPrice", "markPrice")
	if currentPrice <= 0 && rangeHigh > rangeLow {
		currentPrice = (rangeLow + rangeHigh) / 2
	}
	if currentPrice <= 0 {
		return 0
	}
	return math.Round(currentPrice*10) / 10
}

func parsePointArray(node any, exchange, side string) []WebDataSourcePoint {
	raw, ok := node.([]any)
	if !ok {
		return nil
	}
	out := make([]WebDataSourcePoint, 0, len(raw))
	for _, item := range raw {
		switch vv := item.(type) {
		case []any:
			if len(vv) < 2 {
				continue
			}
			price := toFloatFromAny(vv[0])
			value := toFloatFromAny(vv[1])
			leverage := ""
			if len(vv) > 2 {
				leverage = normalizeWebDataSourceLeverage(vv[2])
			}
			if price > 0 && value > 0 {
				out = append(out, WebDataSourcePoint{Exchange: strings.ToUpper(exchange), Side: side, Leverage: leverage, Price: price, LiqValue: value})
			}
		case map[string]any:
			price := firstPositive(vv, "price", "p", "x")
			value := firstPositive(vv, "value", "liqValue", "amount", "y", "notional")
			leverage := normalizeWebDataSourceLeverage(vv["leverage"])
			if leverage == "" {
				leverage = normalizeWebDataSourceLeverage(vv["lev"])
			}
			if leverage == "" {
				leverage = normalizeWebDataSourceLeverage(vv["multiple"])
			}
			ex := exchange
			if s := strings.TrimSpace(fmt.Sprint(vv["exchange"])); s != "" && s != "<nil>" {
				ex = s
			}
			if price > 0 && value > 0 {
				out = append(out, WebDataSourcePoint{Exchange: strings.ToUpper(ex), Side: side, Leverage: leverage, Price: price, LiqValue: value})
			}
		}
	}
	return out
}

func normalizeWebDataSourceLeverage(value any) string {
	if value == nil {
		return ""
	}
	n := toFloatFromAny(value)
	if n == 0 {
		raw := strings.ToLower(strings.TrimSpace(fmt.Sprint(value)))
		raw = strings.NewReplacer("leverage", "", "杠杆", "", "倍", "", "x", "", ",", "").Replace(raw)
		fields := strings.Fields(raw)
		if len(fields) > 0 {
			n, _ = strconv.ParseFloat(fields[0], 64)
		}
	}
	for _, tier := range []int{10, 25, 50, 100} {
		if math.Abs(n-float64(tier)) < 0.01 {
			return strconv.Itoa(tier) + "x"
		}
	}
	return ""
}

func parseLiqMapV2Payload(payload map[string]any) []WebDataSourcePoint {
	entries := make([]map[string]any, 0, 4)
	if liqMap, ok := payload["liqMapV2"].(map[string]any); ok && len(liqMap) > 0 {
		entries = append(entries, payload)
	}
	switch rawData := payload["data"].(type) {
	case []any:
		for _, item := range rawData {
			if entry, ok := item.(map[string]any); ok {
				entries = append(entries, entry)
			}
		}
	case map[string]any:
		entries = append(entries, rawData)
	}
	if len(entries) == 0 {
		return nil
	}

	points := make([]WebDataSourcePoint, 0, 512)
	for _, entry := range entries {
		rangeLow := toFloatFromAny(entry["rangeLow"])
		rangeHigh := toFloatFromAny(entry["rangeHigh"])
		currentPrice := webDataSourcePayloadCurrentPrice(entry, rangeLow, rangeHigh)
		if currentPrice <= 0 {
			currentPrice = webDataSourcePayloadCurrentPrice(payload, toFloatFromAny(payload["rangeLow"]), toFloatFromAny(payload["rangeHigh"]))
		}
		if currentPrice <= 0 {
			continue
		}

		exchange := ""
		if instrument, ok := entry["instrument"].(map[string]any); ok {
			exchange = strings.TrimSpace(fmt.Sprint(instrument["exName"]))
		}
		if exchange == "" || exchange == "<nil>" {
			exchange = strings.TrimSpace(fmt.Sprint(entry["exchange"]))
		}
		if exchange == "" || exchange == "<nil>" {
			exchange = "UNKNOWN"
		}

		liqMap, ok := entry["liqMapV2"].(map[string]any)
		if !ok || len(liqMap) == 0 {
			continue
		}

		for key, rawLevels := range liqMap {
			levels, ok := rawLevels.([]any)
			if !ok {
				continue
			}
			for _, level := range levels {
				row, ok := level.([]any)
				if !ok || len(row) < 2 {
					continue
				}
				price := toFloatFromAny(row[0])
				if price <= 0 {
					price = toFloatFromAny(key)
				}
				value := toFloatFromAny(row[1])
				if price <= 0 || value <= 0 {
					continue
				}

				side := ""
				switch {
				case price < currentPrice:
					side = "long"
				case price > currentPrice:
					side = "short"
				default:
					continue
				}

				leverage := ""
				if len(row) > 2 {
					leverage = normalizeWebDataSourceLeverage(row[2])
				}
				points = append(points, WebDataSourcePoint{
					Exchange: strings.ToUpper(exchange),
					Side:     side,
					Leverage: leverage,
					Price:    price,
					LiqValue: value,
				})
			}
		}
	}
	return points
}

func extractFallbackPoints(payload map[string]any) []WebDataSourcePoint {
	out := make([]WebDataSourcePoint, 0, 256)
	var walk func(any)
	walk = func(node any) {
		switch v := node.(type) {
		case map[string]any:
			price := firstPositive(v, "price", "p", "x")
			value := firstPositive(v, "value", "liqValue", "amount", "y", "notional")
			side := strings.ToLower(strings.TrimSpace(fmt.Sprint(v["side"])))
			ex := strings.ToUpper(strings.TrimSpace(fmt.Sprint(v["exchange"])))
			if price > 0 && value > 0 && (side == "long" || side == "short") {
				leverage := normalizeWebDataSourceLeverage(v["leverage"])
				out = append(out, WebDataSourcePoint{Exchange: ex, Side: side, Leverage: leverage, Price: price, LiqValue: value})
			}
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(payload)
	return out
}

func dedupePoints(points []WebDataSourcePoint) []WebDataSourcePoint {
	out := make([]WebDataSourcePoint, 0, len(points))
	seen := map[string]int{}
	for _, pt := range points {
		key := strings.ToUpper(pt.Exchange) + "|" + pt.Side + "|" + pt.Leverage + "|" + strconv.FormatFloat(math.Round(pt.Price*100)/100, 'f', 2, 64)
		if idx, ok := seen[key]; ok {
			out[idx].LiqValue += pt.LiqValue
			continue
		}
		seen[key] = len(out)
		out = append(out, pt)
	}
	return out
}

func normalizeWebDataSourcePayload(payload map[string]any) ([]WebDataSourcePoint, float64, float64) {
	points := make([]WebDataSourcePoint, 0, 512)
	rangeLow := toFloatFromAny(payload["rangeLow"])
	rangeHigh := toFloatFromAny(payload["rangeHigh"])
	points = append(points, parseLiqMapV2Payload(payload)...)
	var walk func(any, string)
	walk = func(node any, exchange string) {
		switch v := node.(type) {
		case map[string]any:
			ex := exchange
			for _, key := range []string{"exchange", "ex", "name"} {
				if s := strings.TrimSpace(fmt.Sprint(v[key])); s != "" && s != "<nil>" {
					ex = s
					break
				}
			}
			for _, pair := range []struct {
				Key  string
				Side string
			}{
				{"long", "long"}, {"short", "short"}, {"longs", "long"}, {"shorts", "short"},
				{"longData", "long"}, {"shortData", "short"}, {"longLiquidationData", "long"}, {"shortLiquidationData", "short"},
			} {
				if child, ok := v[pair.Key]; ok {
					points = append(points, parsePointArray(child, ex, pair.Side)...)
				}
			}
			for _, child := range v {
				walk(child, ex)
			}
		case []any:
			for _, item := range v {
				walk(item, exchange)
			}
		}
	}
	walk(payload, "")
	if len(points) == 0 {
		points = extractFallbackPoints(payload)
	}
	points = dedupePoints(points)
	if (rangeLow <= 0 || rangeHigh <= 0) && len(points) > 0 {
		for _, point := range points {
			if rangeLow <= 0 || point.Price < rangeLow {
				rangeLow = point.Price
			}
			if rangeHigh <= 0 || point.Price > rangeHigh {
				rangeHigh = point.Price
			}
		}
	}
	sort.Slice(points, func(i, j int) bool {
		if points[i].Price == points[j].Price {
			return points[i].LiqValue > points[j].LiqValue
		}
		return points[i].Price < points[j].Price
	})
	return points, rangeLow, rangeHigh
}

const webDataSourceHookJS = `(() => {
	if (window._liqHookInstalled) return 'hook_exists';
	window._liqHookInstalled = true;
	window._liqData = null;
	window._liqLog = [];
	const captureText = (text, from) => {
		try {
			if (!text || !String(text).includes('liqMapV2')) return;
			window._liqLog.push('hit liqMapV2 via ' + from + ', len=' + String(text).length);
			const parsed = JSON.parse(text);
			window._liqData = parsed;
		} catch(e) {
			try { window._liqLog.push('parse failed via ' + from + ': ' + e.message); } catch(_) {}
		}
	};
	const _orig = JSON.parse;
	JSON.parse = function(str) {
		let res;
		try { res = _orig.call(this, str); } catch(e) { throw e; }
		try {
			if (str && str.includes('liqMapV2')) {
				window._liqLog.push('hit liqMapV2, len=' + str.length);
				window._liqData = res;
			}
		} catch(e) {}
		return res;
	};
	const _fetch = window.fetch;
	if (_fetch) {
		window.fetch = async function(...args) {
			const resp = await _fetch.apply(this, args);
			try { resp.clone().text().then(t => captureText(t, 'fetch')).catch(()=>{}); } catch(e) {}
			return resp;
		};
	}
	const _open = XMLHttpRequest.prototype.open;
	const _send = XMLHttpRequest.prototype.send;
	XMLHttpRequest.prototype.open = function(method, url) {
		this._liqURL = url;
		return _open.apply(this, arguments);
	};
	XMLHttpRequest.prototype.send = function() {
		try {
			this.addEventListener('load', function() {
				try { captureText(this.responseText, 'xhr:' + (this._liqURL || '')); } catch(e) {}
			});
		} catch(e) {}
		return _send.apply(this, arguments);
	};
	return 'hook_injected';
})()`

const webDataSourceHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>页面数据源</title>
<style>:root{--bg:#f5f7fb;--text:#1f2937;--muted:#64748b;--nav-bg:#0b1220;--nav-border:#243145;--nav-text:#eef3f9;--link:#d6deea;--panel-bg:#fff;--panel-border:#dce3ec;--ctl-bg:#fff;--ctl-text:#111827;--ctl-border:#cbd5e1;--chart-border:#e5e7eb}[data-theme="dark"]{--bg:#000;--text:#f8fafc;--muted:#cbd5e1;--nav-bg:#000;--nav-border:#1f2937;--nav-text:#f8fafc;--link:#e2e8f0;--panel-bg:#000;--panel-border:#263041;--ctl-bg:#000;--ctl-text:#f8fafc;--ctl-border:#475569;--chart-border:#263041}html,body{height:100%}body{margin:0;background:var(--bg);color:var(--text);font-family:Inter,system-ui,Segoe UI,Arial,sans-serif;overflow:hidden}.nav{height:56px;background:var(--nav-bg);border-bottom:1px solid var(--nav-border);display:flex;align-items:center;justify-content:space-between;padding:0 20px;position:sticky;top:0;z-index:10;box-sizing:border-box}.nav-left,.nav-right{display:flex;align-items:center;gap:14px}.brand{font-size:18px;font-weight:700;color:var(--nav-text)}.menu a{color:var(--link);text-decoration:none;font-size:16px;margin-right:18px}.menu a.active{color:#fff;font-weight:700}.theme-toggle{display:inline-flex;align-items:center;gap:6px;font-size:13px}.theme-toggle button{height:30px;padding:0 10px;border-radius:999px;border:1px solid rgba(148,163,184,0.45);background:transparent;color:var(--nav-text);cursor:pointer}.theme-toggle button.label{cursor:default;opacity:.92}.theme-toggle button.active{background:rgba(255,255,255,0.12);border-color:rgba(255,255,255,0.18);color:#fff}.wrap{width:100%;height:calc(100vh - 56px);margin:0;padding:12px;box-sizing:border-box;display:flex;flex-direction:column}.grid{display:grid;grid-template-columns:330px minmax(0,1fr);gap:12px;min-height:0;flex:1}.panel{border:1px solid var(--panel-border);background:var(--panel-bg);padding:12px;border-radius:8px;box-sizing:border-box}.grid>.panel{overflow:auto}.main-area{display:flex;flex-direction:column;min-width:0;min-height:0}.small{font-size:12px;color:var(--muted)}.field label{display:block;font-size:12px;color:var(--muted);margin-bottom:6px}.field input,.field select,button{height:36px;border:1px solid var(--ctl-border);border-radius:8px;background:var(--ctl-bg);color:var(--ctl-text);padding:0 10px}.field input{width:100%;box-sizing:border-box}button{cursor:pointer}.primary{background:#0f172a;color:#eef3f9;border-color:#0f172a}.row{display:flex;gap:8px;align-items:center;flex-wrap:wrap}.cards{display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:10px;margin-bottom:10px}.card{border:1px solid var(--panel-border);border-radius:8px;padding:10px;background:var(--panel-bg)}.card .k{font-size:12px;color:var(--muted)}.card .v{margin-top:6px;font-size:22px;font-weight:700}.chart-panel{display:flex;flex-direction:column;min-height:0;flex:1}.chart-head{display:grid;grid-template-columns:minmax(250px,320px) minmax(0,1fr);gap:16px;align-items:start;margin-bottom:8px}.chart-head-main{min-width:0}.chart-toolbar{display:flex;flex-direction:column;align-items:flex-end;gap:6px;min-width:0}.chart-toolbar-top{display:flex;flex-wrap:wrap;justify-content:flex-end;align-items:flex-end;gap:12px;width:100%}.toolbar-primary-controls{display:flex;flex-wrap:wrap;justify-content:flex-end;align-items:flex-end;gap:12px}.window-switch{display:inline-flex;align-items:center;gap:6px;padding:4px;border:1px solid var(--ctl-border);border-radius:999px;background:rgba(148,163,184,0.08)}.window-switch button{height:30px;padding:0 12px;border-radius:999px;border:1px solid transparent;background:transparent;color:var(--ctl-text);font-size:12px;font-weight:600}.window-switch button.active{border-color:rgba(37,99,235,0.35);background:rgba(37,99,235,0.12);color:#60a5fa}.control-section{display:flex;flex-direction:column;align-items:flex-end;gap:6px;width:100%}.control-row{display:flex;flex-wrap:wrap;justify-content:flex-end;gap:12px;width:100%}.control-group{display:flex;flex-direction:column;align-items:flex-end;gap:4px;width:100%}.toolbar-control-group{width:auto}.control-host{display:flex;flex-wrap:wrap;justify-content:flex-end;gap:6px}.chart-wrap{position:relative;flex:1;min-height:0}.chart{width:100%;height:100%;min-height:420px;border:1px solid var(--chart-border);border-radius:8px;display:block;background:var(--panel-bg);box-sizing:border-box;flex:1}.map-tip{position:absolute;display:none;min-width:220px;max-width:280px;background:rgba(2,6,23,.98);color:#f8fafc;border:1px solid rgba(148,163,184,.35);border-radius:11px;padding:12px 15px;font-size:14px;font-weight:500;line-height:1.65;box-shadow:0 10px 28px rgba(2,6,23,.35);pointer-events:none;z-index:5}.runs{max-height:260px;overflow:auto}.runs table{width:100%;border-collapse:collapse}.runs th,.runs td{padding:6px 8px;border-bottom:1px solid var(--panel-border);font-size:12px;text-align:left}.tag{display:inline-block;padding:2px 8px;border-radius:999px;background:rgba(37,99,235,.12);color:#60a5fa;font-size:12px}.log-box{margin-top:12px;max-height:240px;overflow:auto;white-space:pre-wrap;font:12px/1.5 Consolas,Monaco,'Courier New',monospace;border:1px solid var(--panel-border);border-radius:8px;background:var(--panel-bg);padding:10px;box-sizing:border-box}.footer{display:none}.chart-panel{overflow:auto}.chart-wrap{flex:none;height:clamp(420px,44vh,520px)}.chart{height:100%;min-height:0}.map-calculation-area{position:relative;flex:none}.chart-wrap{z-index:1}.map-calculation-guides{position:absolute;inset:0;width:100%;height:100%;z-index:2;pointer-events:none;overflow:hidden}.map-calculation-value-labels{position:absolute;inset:0;z-index:4;pointer-events:none;overflow:hidden}.map-calculation-value-label{position:absolute;z-index:1;white-space:nowrap;font-size:14px;line-height:1;font-weight:650;font-variant-numeric:tabular-nums;transform:translateY(-50%)}.map-calculation-value-label.down{color:#d94e5b;text-align:right}.map-calculation-value-label.up{color:#008b80;text-align:left}.map-calculation{position:relative;z-index:3;flex:none;margin-top:14px;padding:0 8px 8px;overflow-x:auto}.map-calculation-head{display:flex;justify-content:space-between;align-items:flex-end;margin:0 0 8px}.map-calculation-head strong{font-size:16px}.map-calculation table{width:100%;border-collapse:separate;border-spacing:0;font-size:14px}.map-calculation th,.map-calculation td{padding:7px 9px;text-align:left}.map-calculation thead th{font-weight:600;color:var(--muted)}.map-calculation thead th.calc-down{color:#d94e5b}.map-calculation thead th.calc-up{color:#008b80}.map-calculation tbody tr:nth-child(odd){background:rgba(148,163,184,.08)}.map-calculation tbody tr.longest{background:rgba(59,130,246,.1);font-weight:700}.map-calculation tbody td:nth-child(2),.map-calculation tbody td:nth-child(3){text-align:right;font-weight:650;font-variant-numeric:tabular-nums;white-space:nowrap}.map-calculation tbody td.calc-down{color:#d94e5b}.map-calculation tbody td.calc-up{color:#008b80}.calc-value-source.is-aligned{position:absolute!important;width:1px;height:1px;padding:0;margin:-1px;overflow:hidden;clip:rect(0,0,0,0);white-space:nowrap;border:0}@media(max-width:1100px){.grid>.chart-panel{overflow:visible}.chart-wrap{height:clamp(420px,52vh,520px)}}@media(max-width:600px){.map-calculation{padding-left:0;padding-right:0}.map-calculation table{font-size:12px}.map-calculation-value-label{font-size:12px}.map-calculation th,.map-calculation td{padding:7px 4px}}@media (max-width:1320px){.chart-head{grid-template-columns:1fr}.chart-toolbar,.control-section,.control-group{align-items:flex-start}.chart-toolbar-top,.toolbar-primary-controls,.control-host,.control-row{justify-content:flex-start}}@media (max-width:1100px){body{overflow:auto}.wrap{height:auto}.grid{grid-template-columns:1fr}.cards{grid-template-columns:repeat(2,minmax(0,1fr))}.chart{height:560px}}</style></head>
<body><div class="nav"><div class="nav-left"><div class="brand">ETH Liquidation Map</div><div class="menu"><a href="/">清算热区</a><a href="/config">模型配置</a><a href="/monitor">雷区监控</a><a href="/map">盘口汇总</a><a href="/liquidations">强平清算</a><a href="/bubbles">气泡图</a><a href="/webdatasource" class="active">页面数据源</a><a href="/channel">消息通道</a><a href="/analysis">日内分析</a><a href="/analysis-backtest">单因子回测</a><a href="/analysis-backtest-liquidation">&#28165;&#31639;&#22238;&#27979;</a><a href="/analysis-backtest-2fa">双因子回测</a></div></div><div class="nav-right"><div class="theme-toggle"><button class="label" type="button">主题</button><button id="themeDark" onclick="setTheme('dark')">深色</button><button id="themeLight" onclick="setTheme('light')">浅色</button></div><a href="#" onclick="return doUpgrade(event)" style="color:#fff;text-decoration:none;font-size:14px;padding:8px 12px;border-radius:999px;border:1px solid rgba(255,255,255,.18)">升级</a></div></div>
<div class="wrap"><div class="grid"><div class="panel"><h2 style="margin:0 0 8px 0">抓取任务</h2><div id="statusBox" class="small">加载中...</div><div class="field" style="margin-top:12px"><label>抓取间隔（分钟）</label><input id="intervalMin" type="number" min="1" step="1"></div><div class="field" style="margin-top:12px"><label>超时（秒）</label><input id="timeoutSec" type="number" min="5" step="1"></div><div class="field" style="margin-top:12px"><label>Chrome 路径</label><input id="chromePath" placeholder="留空自动探测"></div><div class="field" style="margin-top:12px"><label>Profile 目录</label><input id="profileDir"></div><div class="row" style="margin-top:14px"><button class="primary" onclick="saveSettings()">保存设置</button><button onclick="initSession()">初始抓取</button><button onclick="runNow()">立即抓取</button><select id="runWindow"><option value="">抓取全部窗口</option><option value="1">仅 1 天</option><option value="7">仅 7 天</option><option value="30">仅 30 天</option></select></div><div class="small" id="saveMsg" style="margin-top:8px"></div><div id="stepLog" class="log-box">等待抓取日志...</div><div style="margin-top:16px"><div class="row" style="justify-content:space-between"><h3 style="margin:0">最近运行</h3><span class="tag" id="runState">-</span></div><div class="runs" style="margin-top:8px"><table><thead><tr><th>ID</th><th>窗口</th><th>状态</th><th>记录数</th><th>开始</th><th>错误</th></tr></thead><tbody id="runsBody"></tbody></table></div></div></div><div class="main-area"><div class="cards"><div class="card"><div class="k">当前窗口</div><div class="v" id="cardWindow">-</div></div><div class="card"><div class="k">多单总强度</div><div class="v" id="cardLong">-</div></div><div class="card"><div class="k">空单总强度</div><div class="v" id="cardShort">-</div></div><div class="card"><div class="k">最新抓取</div><div class="v" id="cardTime" style="font-size:16px">-</div></div></div><div class="panel chart-panel"><div class="chart-head"><div class="chart-head-main"><strong>ETH 页面数据源清算地图</strong><div class="small" id="chartMeta">加载中...</div><div class="small">滚轮缩放，按住鼠标左键左右拖动</div></div><div class="chart-toolbar" id="chartToolbar"><div class="chart-toolbar-top"><div id="toolbarPrimaryControls" class="toolbar-primary-controls"></div><input id="windowSel" type="hidden" value="30d"><div class="window-switch" role="group" aria-label="时间窗口"><button type="button" data-window-key="30d" onclick="setWindow('30d')">30D</button><button type="button" data-window-key="7d" onclick="setWindow('7d')">7D</button><button type="button" data-window-key="1d" onclick="setWindow('1d')">1D</button></div></div><div id="labelControlSection" class="control-section"></div></div></div><div id="mapCalculationArea" class="map-calculation-area"><div class="chart-wrap"><canvas id="cv" class="chart" width="1000" height="520"></canvas><div id="mapTip" class="map-tip"></div></div><section id="mapCalculation" class="map-calculation" aria-label="清算距离计算"><div class="map-calculation-head"><strong>清算距离计算</strong><span class="small">端点价格 / 区间累计</span></div><table><thead><tr><th>距现价</th><th class="calc-down">下方多单</th><th class="calc-up">上方空单</th></tr></thead><tbody id="mapCalculationRows"></tbody></table></section><svg id="mapCalculationGuides" class="map-calculation-guides" aria-hidden="true"></svg><div id="mapCalculationValueLabels" class="map-calculation-value-labels" aria-hidden="true"></div></div></div></div></div><div id="globalFooter" class="footer">Code by Yuhao@jiansutech.com - loading - loading - loading</div>
<script>
function setTheme(t){const theme=(t==='dark')?'dark':'light';document.documentElement.setAttribute('data-theme',theme);try{localStorage.setItem('theme',theme);}catch(_){}const bd=document.getElementById('themeDark'),bl=document.getElementById('themeLight');if(bd)bd.classList.toggle('active',theme==='dark');if(bl)bl.classList.toggle('active',theme==='light');requestAnimationFrame(()=>{if(typeof draw==='function')draw();});}
function initTheme(){let t='light';try{t=localStorage.getItem('theme')||'light';}catch(_){}setTheme(t);}
function fmtAmt(n){n=Number(n||0);if(!isFinite(n))return '-';if(n>=1e9)return (n/1e9).toFixed(2)+'B';if(n>=1e6)return (n/1e6).toFixed(2)+'M';if(n>=1e3)return (n/1e3).toFixed(2)+'K';return n.toFixed(2);}
function fmtAxisAmt(n){n=Number(n||0);if(!isFinite(n))return '-';if(n>=1e9)return Math.round(n/1e9)+'B';if(n>=1e6)return Math.round(n/1e6)+'M';if(n>=1e3)return Math.round(n/1e3)+'K';return String(Math.round(n));}
function fmtAxisLimit(n){n=Number(n||0);if(!isFinite(n))return '-';if(n>=1e9)return (n/1e9).toFixed(2)+'B';if(n>=1e6)return (n/1e6).toFixed(2)+'M';if(n>=1e3)return (n/1e3).toFixed(2)+'K';return n.toFixed(2);}
function niceAxisStep(maxValue,targetIntervals){maxValue=Number(maxValue||0);targetIntervals=Math.max(1,Number(targetIntervals||6));if(!(maxValue>0))return 1;const raw=maxValue/targetIntervals,scale=Math.pow(10,Math.floor(Math.log10(raw))),ratio=raw/scale;return (ratio<=1?1:ratio<=2?2:ratio<=2.5?2.5:ratio<=5?5:10)*scale;}
function fmtCoinglassAxisAmt(value){const n=Number(value||0),abs=Math.abs(n),unit=abs>=1e9?1e9:(abs>=1e6?1e6:(abs>=1e3?1e3:1)),suffix=unit===1e9?'B':(unit===1e6?'M':(unit===1e3?'K':''));if(!suffix)return String(Math.round(n*100)/100);return(Math.trunc((n/unit)*100)/100).toFixed(2)+suffix;}
function normalizeCoinglassAxisLabel(value,label){const text=String(label==null?'':label).trim();return !text||/^[-+]?\d+(?:\.\d+)?$/.test(text)?fmtCoinglassAxisAmt(value):text;}
function resolveMapAxis(remote,fallbackMax,fallbackStep){const r=remote||{},min=Number(r.min),max=Number(r.max),valid=Number.isFinite(min)&&Number.isFinite(max)&&max>min;const axisMin=valid?min:0,axisMax=valid?max:Math.max(1,Number(fallbackMax||1)),interval=Number(r.interval||fallbackStep||niceAxisStep(axisMax,6));let ticks=valid&&Array.isArray(r.ticks)?r.ticks.map(t=>({value:Number(t&&t.value),label:normalizeCoinglassAxisLabel(Number(t&&t.value),t&&t.label)})).filter(t=>Number.isFinite(t.value)&&t.value>=axisMin&&t.value<=axisMax):[];if(!ticks.length&&interval>0){let v=valid?Math.ceil(axisMin/interval)*interval:0;for(let i=0;v<axisMax&&i<1000;i++,v+=interval)ticks.push({value:v,label:''});}ticks.sort((a,b)=>a.value-b.value);if(!valid)ticks=ticks.map(t=>({value:t.value,label:fmtAxisAmt(t.value)}));return{min:axisMin,max:axisMax,minLabel:valid?normalizeCoinglassAxisLabel(axisMin,r.min_label):fmtAxisAmt(axisMin),maxLabel:valid?normalizeCoinglassAxisLabel(axisMax,r.max_label):fmtAxisLimit(axisMax),interval,ticks};}
function mapAxisY(axis,value,padT,by){const y=by-((Number(value)-axis.min)/Math.max(1e-12,axis.max-axis.min))*(by-padT);return Math.max(padT,Math.min(by,y));}
function mapAxisHasTick(axis,value){const eps=Math.max(1,Math.abs(value))*1e-9;return(axis.ticks||[]).some(t=>Math.abs(Number(t.value)-value)<=eps);}
function drawMapYAxis(x,axis,side,padT,by,padL,padR,W,drawGrid){const at=side==='left'?padL:W-padR;x.strokeStyle='#e5e7eb';x.beginPath();x.moveTo(at,padT);x.lineTo(at,by);x.stroke();const minY=mapAxisY(axis,axis.min,padT,by),maxY=mapAxisY(axis,axis.max,padT,by);if(drawGrid){for(const v of [axis.min,axis.max]){const y=mapAxisY(axis,v,padT,by);x.beginPath();x.moveTo(padL,y);x.lineTo(W-padR,y);x.stroke();}}const drawLabel=(value,label)=>{const y=mapAxisY(axis,value,padT,by);if(y<padT-2||y>by+2)return;x.fillStyle='#64748b';x.fillText(label||fmtAxisAmt(value),side==='left'?6:W-padR+8,y+4);};for(const tick of axis.ticks||[]){const value=Number(tick.value),y=mapAxisY(axis,value,padT,by);if(y<padT-2||y>by+2)continue;if(drawGrid){x.beginPath();x.moveTo(padL,y);x.lineTo(W-padR,y);x.stroke();}const atBoundary=mapAxisHasTick(axis,value)&&(Math.abs(value-axis.min)<=Math.max(1,Math.abs(axis.min))*1e-9||Math.abs(value-axis.max)<=Math.max(1,Math.abs(axis.max))*1e-9);if(!atBoundary&&(Math.abs(y-minY)<14||Math.abs(y-maxY)<14))continue;drawLabel(value,tick.label);}if(!mapAxisHasTick(axis,axis.min))drawLabel(axis.min,axis.minLabel||fmtAxisAmt(axis.min));if(!mapAxisHasTick(axis,axis.max))drawLabel(axis.max,axis.maxLabel||fmtAxisLimit(axis.max));}
function fmtYi(n){n=Number(n||0);if(!isFinite(n))return '-';return (n/1e8).toFixed(2)+'亿';}
function fmtPrice(n){n=Number(n||0);if(!isFinite(n))return '-';return n.toLocaleString('zh-CN',{minimumFractionDigits:1,maximumFractionDigits:1});}
function fmtTime(ts){if(!ts)return '-';return new Date(ts).toLocaleString('zh-CN',{hour12:false});}
function escHTML(v){return String(v||'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));}
const sharedWindowDaysKey='preferred_window_days';
function saveSharedWindowDays(days){const n=Number(days);if(!(n===0||n===1||n===7||n===30))return;try{localStorage.setItem(sharedWindowDaysKey,String(n));}catch(_){}}
function loadSharedWindowDays(){try{const raw=localStorage.getItem(sharedWindowDaysKey);const n=Number(raw);if(n===0||n===1||n===7||n===30)return n;}catch(_){}return null;}
const bandLabelOptions=[10,20,30,40,50,60,70,80,90,100,150,200,250,300];
const bandLabelStorageKey='webdatasource_band_labels_by_window_v1';
const labelScaleStorageKey='webdatasource_label_scale_v1';
const top3LabelStorageKey='webdatasource_top3_labels_by_window_v1';
const labelScaleStep=0.1;
const labelScaleMin=0.7;
const labelScaleMax=1.6;
function normalizeWindowKey(key){key=String(key||'').toLowerCase();return(key==='1d'||key==='7d'||key==='30d')?key:'30d';}
function normalizeLabelScale(value){value=Number(value);if(!isFinite(value))return 1;value=Math.round(value/labelScaleStep)*labelScaleStep;if(value<labelScaleMin)value=labelScaleMin;if(value>labelScaleMax)value=labelScaleMax;return Math.round(value*100)/100;}
function loadLabelScale(){try{return normalizeLabelScale(localStorage.getItem(labelScaleStorageKey));}catch(_){return 1;}}
function defaultTop3LabelVisibility(){return{long:true,short:true};}
function normalizeTop3LabelVisibility(raw){const base=defaultTop3LabelVisibility();const out={long:base.long,short:base.short};if(raw&&typeof raw==='object'){if(typeof raw.long==='boolean')out.long=raw.long;if(typeof raw.short==='boolean')out.short=raw.short;}return out;}
function loadBandLabelSelections(){const empty={'1d':[],'7d':[],'30d':[]};try{const parsed=JSON.parse(localStorage.getItem(bandLabelStorageKey)||'{}');if(!parsed||typeof parsed!=='object')return empty;const out={};for(const key of Object.keys(empty)){const raw=Array.isArray(parsed[key])?parsed[key]:[];const seen=new Set();out[key]=[];for(const item of raw){const n=Number(item);if(!bandLabelOptions.includes(n)||seen.has(n))continue;seen.add(n);out[key].push(n);}out[key].sort((a,b)=>a-b);}return out;}catch(_){return empty;}}
function loadTop3LabelVisibility(){const windows={'1d':defaultTop3LabelVisibility(),'7d':defaultTop3LabelVisibility(),'30d':defaultTop3LabelVisibility()};try{const parsed=JSON.parse(localStorage.getItem(top3LabelStorageKey)||'{}');if(!parsed||typeof parsed!=='object')return windows;const out={};for(const key of Object.keys(windows)){out[key]=normalizeTop3LabelVisibility(parsed[key]);}return out;}catch(_){return windows;}}
let labelScale=loadLabelScale();
let bandLabelSelections=loadBandLabelSelections();
let top3LabelVisibility=loadTop3LabelVisibility();
function persistLabelScale(){try{localStorage.setItem(labelScaleStorageKey,String(labelScale));}catch(_){}}
function persistBandLabelSelections(){try{localStorage.setItem(bandLabelStorageKey,JSON.stringify(bandLabelSelections));}catch(_){}}
function persistTop3LabelVisibility(){try{localStorage.setItem(top3LabelStorageKey,JSON.stringify(top3LabelVisibility));}catch(_){}}
function selectedBandSet(windowKey){return new Set((bandLabelSelections[normalizeWindowKey(windowKey)]||[]).slice());}
function top3Visibility(windowKey){const key=normalizeWindowKey(windowKey);const current=top3LabelVisibility[key];const normalized=normalizeTop3LabelVisibility(current);top3LabelVisibility[key]=normalized;return normalized;}
function currentWindowKey(){const el=document.getElementById('windowSel');return normalizeWindowKey(el&&el.value);}
function syncWindowButtons(windowKey){const key=normalizeWindowKey(windowKey);for(const btn of document.querySelectorAll('[data-window-key]')){const active=btn.getAttribute('data-window-key')===key;btn.classList.toggle('active',active);btn.setAttribute('aria-pressed',active?'true':'false');}}
function setWindow(windowKey){const el=document.getElementById('windowSel');if(!el)return;const key=normalizeWindowKey(windowKey);el.value=key;syncWindowButtons(key);loadMap();}
function ensureBandControls(){let host=document.getElementById('bandControls');let sizeHost=document.getElementById('labelSizeControls');let top3Host=document.getElementById('top3Controls');if(host&&sizeHost&&top3Host)return host;const toolbar=document.getElementById('chartToolbar');if(!toolbar)return null;let section=document.getElementById('labelControlSection');if(!section){section=document.createElement('div');section.id='labelControlSection';section.className='control-section';toolbar.appendChild(section);}let topRow=document.getElementById('toolbarPrimaryControls');if(!topRow){topRow=document.createElement('div');topRow.id='toolbarPrimaryControls';topRow.className='toolbar-primary-controls';const toolbarTop=document.querySelector('.chart-toolbar-top');if(toolbarTop)toolbarTop.insertBefore(topRow,toolbarTop.firstChild);}if(!document.getElementById('top3Controls')){const top3Wrap=document.createElement('div');top3Wrap.className='control-group toolbar-control-group';const top3Label=document.createElement('div');top3Label.className='small';top3Label.textContent='多空Top3';top3Host=document.createElement('div');top3Host.id='top3Controls';top3Host.className='control-host';top3Wrap.appendChild(top3Label);top3Wrap.appendChild(top3Host);topRow.appendChild(top3Wrap);}if(!document.getElementById('labelSizeControls')){const sizeWrap=document.createElement('div');sizeWrap.className='control-group toolbar-control-group';const sizeLabel=document.createElement('div');sizeLabel.className='small';sizeLabel.textContent='标签大小';sizeHost=document.createElement('div');sizeHost.id='labelSizeControls';sizeHost.className='control-host';sizeHost.style.alignItems='center';sizeWrap.appendChild(sizeLabel);sizeWrap.appendChild(sizeHost);topRow.appendChild(sizeWrap);}if(!document.getElementById('bandControls')){const bandWrap=document.createElement('div');bandWrap.className='control-group';const label=document.createElement('div');label.className='small';label.textContent='标签档位';host=document.createElement('div');host.id='bandControls';host.className='control-host';bandWrap.appendChild(label);bandWrap.appendChild(host);section.appendChild(bandWrap);}return document.getElementById('bandControls');}
function renderLabelSizeControls(){ensureBandControls();const host=document.getElementById('labelSizeControls');if(!host)return;renderedLabelScaleValue=labelScale;const downDisabled=labelScale<=labelScaleMin+0.001,upDisabled=labelScale>=labelScaleMax-0.001;const btnStyle=disabled=>['height:28px','padding:0 10px','border-radius:999px','border:1px solid '+(disabled?'rgba(148,163,184,0.35)':'var(--ctl-border)'),'background:'+(disabled?'rgba(148,163,184,0.08)':'var(--ctl-bg)'),'color:'+(disabled?'#94a3b8':'var(--ctl-text)'),'font-size:12px','cursor:'+(disabled?'not-allowed':'pointer')].join(';');const valueStyle=['min-width:58px','height:28px','line-height:28px','padding:0 10px','border-radius:999px','background:rgba(37,99,235,0.10)','color:#1d4ed8','font-size:12px','font-weight:600','text-align:center'].join(';');host.innerHTML='<button type="button" onclick="adjustLabelScale(-'+labelScaleStep.toFixed(1)+')" '+(downDisabled?'disabled ':'')+'style="'+btnStyle(downDisabled)+'">A-</button><div style="'+valueStyle+'">'+Math.round(labelScale*100)+'%</div><button type="button" onclick="resetLabelScale()" style="'+btnStyle(false)+'">默认</button><button type="button" onclick="adjustLabelScale('+labelScaleStep.toFixed(1)+')" '+(upDisabled?'disabled ':'')+'style="'+btnStyle(upDisabled)+'">A+</button>';}
function renderTop3Controls(windowKey){ensureBandControls();const host=document.getElementById('top3Controls');if(!host)return;const key=normalizeWindowKey(windowKey);const visibility=top3Visibility(key);renderedTop3ControlsKey=key+'|'+(visibility.long?'1':'0')+(visibility.short?'1':'0');const item=(side,label)=>{const active=!!visibility[side];const style=['display:inline-flex','align-items:center','gap:6px','padding:4px 8px','border-radius:999px','border:1px solid '+(active?'rgba(37,99,235,0.45)':'var(--ctl-border)'),'background:'+(active?'rgba(37,99,235,0.10)':'var(--ctl-bg)'),'color:'+(active?'#1d4ed8':'var(--ctl-text)'),'font-size:12px','cursor:pointer','user-select:none'].join(';');return '<label style="'+style+'"><input type="checkbox" onchange="toggleTop3LabelVisibility(\''+side+'\')" '+(active?'checked ':'')+'style="margin:0;width:14px;height:14px;accent-color:#2563eb"><span>'+label+'</span></label>';};host.innerHTML=item('short','空单Top3')+item('long','多单Top3');}
function renderBandControls(windowKey){const host=ensureBandControls();if(!host)return;const key=normalizeWindowKey(windowKey);const selected=selectedBandSet(key);renderedBandControlsKey=key;host.innerHTML=bandLabelOptions.map(band=>{const active=selected.has(band);const style=['display:inline-flex','align-items:center','gap:6px','padding:4px 8px','border-radius:999px','border:1px solid '+(active?'rgba(37,99,235,0.45)':'var(--ctl-border)'),'background:'+(active?'rgba(37,99,235,0.10)':'var(--ctl-bg)'),'color:'+(active?'#1d4ed8':'var(--ctl-text)'),'font-size:12px','cursor:pointer','user-select:none'].join(';');return '<label style="'+style+'"><input type="checkbox" value="'+band+'" onchange="toggleBandLabel('+band+')" '+(active?'checked ':'')+'style="margin:0;width:14px;height:14px;accent-color:#2563eb"><span>'+band+'点</span></label>';}).join('');}
function toggleBandLabel(band){band=Number(band);if(!bandLabelOptions.includes(band))return;const key=currentWindowKey();const selected=selectedBandSet(key);if(selected.has(band))selected.delete(band);else selected.add(band);bandLabelSelections[normalizeWindowKey(key)]=bandLabelOptions.filter(value=>selected.has(value));persistBandLabelSelections();renderBandControls(key);draw();}
let currentMap=null;
let mapViewMin=null;
let mapViewMax=null;
let mapDrag=false;
let mapLastX=0;
let mapPointerId=null;
let mapHoverMeta=null;
let mapBarHoverMeta=[];
let mapWindowKey='';
let renderedBandControlsKey='';
let renderedLabelScaleValue=null;
let renderedTop3ControlsKey='';
function adjustLabelScale(delta){const next=normalizeLabelScale(labelScale+Number(delta||0));if(Math.abs(next-labelScale)<0.001){renderLabelSizeControls();return;}labelScale=next;persistLabelScale();renderLabelSizeControls();draw();}
function resetLabelScale(){if(Math.abs(labelScale-1)<0.001){renderLabelSizeControls();return;}labelScale=1;persistLabelScale();renderLabelSizeControls();draw();}
function toggleTop3LabelVisibility(side){side=String(side||'').toLowerCase();if(side!=='long'&&side!=='short')return;const key=currentWindowKey();const visibility=top3Visibility(key);visibility[side]=!visibility[side];top3LabelVisibility[normalizeWindowKey(key)]={long:!!visibility.long,short:!!visibility.short};persistTop3LabelVisibility();renderTop3Controls(key);draw();}
const leverageOrder=['10x','25x','50x','100x','unknown'];
const leverageStyle={'10x':{fill:'rgba(124,193,231,0.72)',stroke:'rgba(105,180,220,0.98)',swatch:'#7cc1e7'},'25x':{fill:'rgba(82,127,255,0.78)',stroke:'rgba(69,109,239,0.98)',swatch:'#527fff'},'50x':{fill:'rgba(255,193,0,0.78)',stroke:'rgba(240,177,0,0.98)',swatch:'#ffc100'},'100x':{fill:'rgba(255,131,24,0.72)',stroke:'rgba(255,127,18,0.98)',swatch:'#ff8318'},unknown:{fill:'rgba(148,163,184,0.58)',stroke:'rgba(100,116,139,0.90)',swatch:'#94a3b8'}};
const exchangeOrder=['BINANCE','OKX','BYBIT','BITGET','GATE','MEXC','HTX','KUCOIN','DERIBIT','BITMEX','HYPERLIQUID','UNKNOWN'];
const exchangeLabels={BINANCE:'Binance',OKX:'OKX',BYBIT:'Bybit',BITGET:'Bitget',GATE:'Gate',MEXC:'MEXC',HTX:'HTX',KUCOIN:'KuCoin',DERIBIT:'Deribit',BITMEX:'BitMEX',HYPERLIQUID:'Hyperliquid',UNKNOWN:'Other'};
const exchangePalette=[{fill:'rgba(255,131,24,0.72)',stroke:'rgba(255,127,18,0.98)',swatch:'#ff8318'},{fill:'rgba(255,193,0,0.78)',stroke:'rgba(240,177,0,0.98)',swatch:'#ffc100'},{fill:'rgba(97,205,215,0.76)',stroke:'rgba(71,184,197,0.98)',swatch:'#61cdd7'},{fill:'rgba(82,127,255,0.76)',stroke:'rgba(69,109,239,0.98)',swatch:'#527fff'},{fill:'rgba(168,117,255,0.72)',stroke:'rgba(147,91,237,0.98)',swatch:'#a875ff'},{fill:'rgba(16,185,129,0.72)',stroke:'rgba(13,148,136,0.98)',swatch:'#10b981'}];
function leverageKey(v){const s=String(v||'').toLowerCase().replace(/\s+/g,'');const m=s.match(/(?:^|[^0-9])(100|50|25|10)(?:x|倍)?(?:$|[^0-9])/);return m?m[1]+'x':'unknown';}
function exchangeKey(v){return String(v||'').trim().toUpperCase()||'UNKNOWN';}
function stackDimensionOrder(points,stackBy){if(stackBy==='exchange'){const present=new Set((points||[]).map(pt=>exchangeKey(pt.exchange)));return Array.from(present).sort((a,b)=>{const ai=exchangeOrder.indexOf(a),bi=exchangeOrder.indexOf(b);return(ai<0?exchangeOrder.length:ai)-(bi<0?exchangeOrder.length:bi)||a.localeCompare(b);});}const hasUnknown=(points||[]).some(pt=>leverageKey(pt.leverage)==='unknown');return leverageOrder.filter(key=>key!=='unknown'||hasUnknown);}
function stackDimensionStyle(key,stackBy,index){if(stackBy!=='exchange')return leverageStyle[key]||leverageStyle.unknown;const rank=Number.isInteger(index)&&index>=0?index:Math.max(0,stackDimensionOrder(currentMap&&currentMap.points,stackBy).indexOf(key));return exchangePalette[rank%exchangePalette.length];}
function stackDimensionLabel(key,stackBy){return stackBy==='exchange'?(exchangeLabels[key]||key):key;}
function ensureStackLegend(points,stackBy){const chartWrap=document.querySelector('.chart-wrap');if(!chartWrap||!chartWrap.parentElement)return;let host=document.getElementById('leverageLegend');if(!host){host=document.createElement('div');host.id='leverageLegend';host.style.cssText='display:flex;justify-content:center;align-items:center;gap:14px;flex-wrap:wrap;padding:0 4px 4px;min-height:20px;font-size:12px;color:var(--muted,#64748b);flex:none';chartWrap.parentElement.insertBefore(host,chartWrap);}const items=stackDimensionOrder(points,stackBy);host.innerHTML=items.map((key,index)=>{const style=stackDimensionStyle(key,stackBy,index);return'<span style="display:inline-flex;align-items:center;gap:5px"><i style="display:inline-block;width:9px;height:9px;background:'+style.swatch+';border-radius:2px"></i>'+stackDimensionLabel(key,stackBy)+'</span>';}).join('');}
function buildStackGroups(points,stackBy){
const groups=new Map();
for(const pt of points||[]){const price=Number(pt.price||0),val=Number(pt.liq_value||0);if(!(price>0&&val>0))continue;const side=String(pt.side||'').toLowerCase()==='short'?'short':'long';const key=side+'|'+price.toFixed(4);let g=groups.get(key);if(!g){g={side,price,total:0,parts:{}};groups.set(key,g);}const dimension=stackBy==='exchange'?exchangeKey(pt.exchange):leverageKey(pt.leverage);g.parts[dimension]=(g.parts[dimension]||0)+val;g.total+=val;}
return Array.from(groups.values()).sort((a,b)=>a.price-b.price);
}
function topStackLabels(groups){const out=[];for(const side of ['long','short']){out.push(...groups.filter(g=>g.side===side).sort((a,b)=>b.total-a.total).slice(0,3));}return out;}
function groupLabelKey(g){return String(g&&g.side||'')+'|'+Number(g&&g.price||0).toFixed(4);}
function buildCumulativeSeries(groups,side,minP,maxP){const arr=groups.filter(g=>g.side===side&&g.price>=minP&&g.price<=maxP&&g.total>0).sort((a,b)=>side==='long'?b.price-a.price:a.price-b.price);let run=0;return arr.map(g=>{run+=Number(g.total||0);return{price:Number(g.price||0),total:run};});}
function nearestBandGroup(allGroups,side,close,targetPrice){if(!(close>0))return null;let best=null,bestDiff=Infinity;for(const g of allGroups||[]){const price=Number(g&&g.price||0),total=Number(g&&g.total||0);if(!(price>0&&total>0)||String(g&&g.side||'')!==side)continue;if(side==='short'&&!(price>=close&&price<=targetPrice))continue;if(side==='long'&&!(price<=close&&price>=targetPrice))continue;const diff=Math.abs(price-targetPrice);if(diff<bestDiff||(diff===bestDiff&&best&&Math.abs(price-close)<Math.abs(Number(best.price||0)-close))){best=g;bestDiff=diff;}}return best;}
function bandRangeTotal(allGroups,side,close,targetPrice){if(!(close>0&&targetPrice>0))return 0;let total=0;for(const g of allGroups||[]){const price=Number(g&&g.price||0),val=Number(g&&g.total||0);if(!(price>0&&val>0)||String(g&&g.side||'')!==side)continue;if(side==='short'&&price>=close&&price<=targetPrice)total+=val;else if(side==='long'&&price<=close&&price>=targetPrice)total+=val;}return total;}
const mapCalculationBands=[10,20,30,40,50,60,80,100,150];
function renderMapCalculation(data){const body=document.getElementById('mapCalculationRows');if(!body)return;const valid=!!(data&&data.has_data&&Number(data.current_price)>0&&Array.isArray(data.points)&&data.points.length);const close=valid?Number(data.current_price):0;const groups=valid?buildStackGroups(data.points,'exchange'):[];const hasLong=groups.some(g=>g.side==='long'&&g.price<=close&&g.total>0);const hasShort=groups.some(g=>g.side==='short'&&g.price>=close&&g.total>0);let html='';for(const band of mapCalculationBands){const downPrice=close-band,upPrice=close+band;const down=valid&&hasLong&&downPrice>0?fmtPrice(downPrice)+' / '+fmtYi(bandRangeTotal(groups,'long',close,downPrice)):'-';const up=valid&&hasShort&&upPrice>0?fmtPrice(upPrice)+' / '+fmtYi(bandRangeTotal(groups,'short',close,upPrice)):'-';html+='<tr data-calculation-band="'+band+'"><td>'+band+' 点内</td><td class="calc-down"><span class="calc-value-source">'+down+'</span></td><td class="calc-up"><span class="calc-value-source">'+up+'</span></td></tr>';}body.innerHTML=html;}
function drawMapCalculationGuides(){
const svg=document.getElementById('mapCalculationGuides'),labels=document.getElementById('mapCalculationValueLabels'),area=document.getElementById('mapCalculationArea'),canvas=document.getElementById('cv'),body=document.getElementById('mapCalculationRows');
if(!svg||!labels||!area||!canvas||!body)return;
svg.replaceChildren();labels.replaceChildren();body.querySelectorAll('.calc-value-source.is-aligned').forEach(function(source){source.classList.remove('is-aligned');});
const data=currentMap;
if(!data||!data.has_data||!(data.points||[]).length)return;
const close=Number(data.current_price||0),baseMin=Number(data.range_low||0),baseMax=Number(data.range_high||0),minP=Number(mapViewMin==null?baseMin:mapViewMin),maxP=Number(mapViewMax==null?baseMax:mapViewMax);
if(!(close>0&&maxP>minP))return;
const areaRect=area.getBoundingClientRect(),canvasRect=canvas.getBoundingClientRect(),areaW=area.clientWidth,areaH=area.clientHeight;
if(!(areaW>0&&areaH>0&&canvasRect.width>0&&canvasRect.height>0))return;
const W=Math.max(760,Math.floor(canvasRect.width)),H=Math.max(420,Math.floor(canvasRect.height)),padL=70,padR=78,padB=40,plotW=W-padL-padR,span=maxP-minP,scale=canvasRect.width/W,canvasLeft=canvasRect.left-areaRect.left;
const plotLeft=canvasLeft+padL*scale,plotRight=canvasLeft+(W-padR)*scale,projectX=price=>canvasLeft+(padL+((price-minP)/span)*plotW)*scale,clampX=x=>Math.max(plotLeft,Math.min(plotRight,x)),mapX=price=>clampX(projectX(price));
const baseY=canvasRect.top-areaRect.top+(H-padB)*(canvasRect.height/H),currentX=mapX(close);
svg.setAttribute('viewBox','0 0 '+areaW+' '+areaH);
const addLine=function(x1,y1,x2,y2,color,opacity,dash){const line=document.createElementNS('http://www.w3.org/2000/svg','line');line.setAttribute('x1',String(x1));line.setAttribute('y1',String(y1));line.setAttribute('x2',String(x2));line.setAttribute('y2',String(y2));line.setAttribute('stroke',color);line.setAttribute('stroke-opacity',String(opacity));line.setAttribute('stroke-width','1');if(dash)line.setAttribute('stroke-dasharray',dash);svg.appendChild(line);};
const rows=Array.from(body.querySelectorAll('tr[data-calculation-band]'));
if(!rows.length)return;
const areaBottom=areaRect.bottom-areaRect.top;
addLine(currentX,baseY,currentX,areaBottom,'#d94e5b',0.28,'3 3');
for(const row of rows){
  const band=Number(row.getAttribute('data-calculation-band')||0),rowRect=row.getBoundingClientRect(),rowY=rowRect.top-areaRect.top+rowRect.height/2,firstCell=row.querySelector('td:first-child'),leftBoundary=firstCell?firstCell.getBoundingClientRect().right-areaRect.left+8:8;
  if(!(band>0))continue;
  const drawSide=function(target,side,cell){
    if(!cell)return;
    const source=cell.querySelector('.calc-value-source'),value=String(source?source.textContent:cell.textContent||'').trim();
    if(!value||value==='-')return;
    const boundedTarget=Math.max(minP,Math.min(maxP,target)),endX=mapX(boundedTarget),color=side==='long'?'#d94e5b':'#008b80';
    addLine(endX,baseY,endX,rowY,color,0.2,'');
    addLine(currentX,rowY,endX,rowY,color,0.48,'');
    addLine(endX,rowY-4,endX,rowY+4,color,0.7,'');
    const label=document.createElement('span');
    label.className='map-calculation-value-label '+(side==='long'?'down':'up');label.textContent=value;label.style.top=rowY+'px';labels.appendChild(label);
    if(source)source.classList.add('is-aligned');
    const width=label.getBoundingClientRect().width,gap=8,rightLimit=areaW-width-8,keepLongLabelLeft=side==='long'&&[80,100,150].includes(band);
    let left;
    if(side==='long'){
      left=endX-gap-width;
      if(keepLongLabelLeft){if(left<0)left=endX+gap;}
      else if(left<leftBoundary)left=endX+gap;
      if(left+width>currentX-gap)left=currentX-gap-width;
    }else{
      left=endX+gap;
      if(left>rightLimit)left=endX-gap-width;
      if(left<currentX+gap)left=currentX+gap;
    }
    const leftLimit=keepLongLabelLeft?0:leftBoundary;
    left=Math.max(leftLimit,Math.min(left,Math.max(leftLimit,rightLimit)));
    label.style.left=left+'px';
  };
  drawSide(close-band,'long',row.querySelector('.calc-down'));
  drawSide(close+band,'short',row.querySelector('.calc-up'));
}
}
function buildBandLabelEntries(allGroups,close,minP,maxP){const out=[];const seen=new Set();for(const band of (bandLabelSelections[currentWindowKey()]||[])){for(const target of [{side:'short',price:close+band},{side:'long',price:close-band}]){if(!(target.price>=minP&&target.price<=maxP))continue;const g=nearestBandGroup(allGroups,target.side,close,target.price);if(!g)continue;const anchorPrice=Number(g.price||0);if(!(anchorPrice>=minP&&anchorPrice<=maxP))continue;const anchorKey=groupLabelKey(g);if(seen.has(anchorKey))continue;seen.add(anchorKey);out.push({side:target.side,price:anchorPrice,total:Number(g.total||0),display_price:Math.round(target.price*10)/10,cumulative:bandRangeTotal(allGroups,target.side,close,target.price),display_pct:close>0?((target.price-close)/close*100):0,anchor_price:anchorPrice,anchor_value:Number(g.total||0),anchor_key:anchorKey});}}return out;}
function sideGroupsForClose(groups,close){if(!(close>0))return groups;return groups.filter(g=>(g.side==='long'&&g.price<=close)||(g.side==='short'&&g.price>=close));}
function cumulativeAmountFromClose(groups,target,close){
if(!target||!(close>0)) return 0;
const side=String(target.side||'').toLowerCase()==='short'?'short':'long';
const targetPrice=Number(target.price||0);
if(!(targetPrice>0)) return 0;
let total=0;
for(const g of groups||[]){
const price=Number(g&&g.price||0),val=Number(g&&g.total||0),gSide=String(g&&g.side||'').toLowerCase()==='short'?'short':'long';
if(!(price>0&&val>0)||gSide!==side) continue;
if(side==='long'&&price<=close&&price>=targetPrice) total+=val;
if(side==='short'&&price>=close&&price<=targetPrice) total+=val;
}
return total;
}
function hideMapTip(){const tip=document.getElementById('mapTip');if(tip)tip.style.display='none';}
function showMapTip(hit,ev){
const tip=document.getElementById('mapTip');
const wrap=document.querySelector('.chart-wrap');
if(!tip||!wrap||!hit)return;
tip.innerHTML='<div>价格: $'+fmtPrice(hit.price)+'</div>'+
'<div>当前清算金额: '+fmtYi(hit.total)+'</div>'+
'<div>累计清算金额: '+fmtYi(hit.cumulative)+'</div>'+
'<div>到收盘价差异: '+((Number(hit.pct||0)>=0)?'+':'')+Number(hit.pct||0).toFixed(2)+'%</div>';
tip.style.display='block';
const wr=wrap.getBoundingClientRect();
let left=(ev.clientX-wr.left)+14,top=(ev.clientY-wr.top)+14;
tip.style.left='0px';tip.style.top='0px';
const tw=tip.offsetWidth||220,th=tip.offsetHeight||110;
if(left+tw>wr.width-10)left=Math.max(8,wr.width-10-tw);
if(top+th>wr.height-10)top=Math.max(8,wr.height-10-th);
tip.style.left=left+'px';tip.style.top=top+'px';
}
const sideCurveStyle={long:{fillTop:'rgba(239,68,68,0.24)',fillBottom:'rgba(239,68,68,0.08)',stroke:'rgba(239,68,68,0.96)'},short:{fillTop:'rgba(16,185,129,0.24)',fillBottom:'rgba(16,185,129,0.08)',stroke:'rgba(13,148,136,0.96)'}};
const sideLabelStyle={long:{bg:'rgba(254,242,242,0.96)',stroke:'rgba(239,68,68,0.96)',text:'rgba(185,28,28,0.98)',line:'rgba(239,68,68,0.96)'},short:{bg:'rgba(236,253,245,0.96)',stroke:'rgba(16,185,129,0.96)',text:'rgba(6,95,70,0.98)',line:'rgba(13,148,136,0.96)'}};
function rectsOverlap(a,b,pad=4){return !(a.x+a.w+pad<b.x||b.x+b.w+pad<a.x||a.y+a.h+pad<b.y||b.y+b.h+pad<a.y);}
function placeLabel(px,py,bw,bh,W,H,padB,occupied){
const gapX=Math.max(8,Math.round(8*labelScale)),aboveGap=Math.max(18,Math.round(bh*0.88)),belowGap=Math.max(10,Math.round(10*labelScale)),farAboveGap=Math.max(24,Math.round(bh*1.12)),farBelowGap=Math.max(18,Math.round(18*labelScale));
const tries=[{x:px+gapX,y:py-aboveGap},{x:px-bw-gapX,y:py-aboveGap},{x:px+gapX,y:py+belowGap},{x:px-bw-gapX,y:py+belowGap},{x:px-bw/2,y:py-farAboveGap},{x:px-bw/2,y:py+farBelowGap}];
for(const t of tries){let r={x:Math.max(6,Math.min(t.x,W-6-bw)),y:Math.max(6,Math.min(t.y,H-padB-bh)),w:bw,h:bh};if(!occupied.some(o=>rectsOverlap(r,o))){occupied.push(r);return r;}}
let r={x:Math.max(6,Math.min(px+gapX,W-6-bw)),y:Math.max(6,Math.min(py-aboveGap,H-padB-bh)),w:bw,h:bh};for(let step=0;step<8&&occupied.some(o=>rectsOverlap(r,o));step++){r.y=Math.max(6,Math.min(r.y+(step%2===0?1:-1)*(bh+Math.max(8,Math.round(8*labelScale)))*(Math.floor(step/2)+1),H-padB-bh));}
occupied.push(r);return r;
}
function labelLinesForGroup(g,close,allGroups){const displayPrice=Number(g&&((g.display_price!=null)?g.display_price:g.price)||0),total=Number(g&&g.total||0),pct=Number(g&&((g.display_pct!=null)?g.display_pct:(close>0?((Number(g&&g.price||0)-close)/close*100):0))||0),cum=(g&&g.cumulative!=null)?Number(g.cumulative||0):cumulativeAmountFromClose(allGroups,g,close);return['$'+fmtPrice(displayPrice),fmtYi(total),'累计'+fmtYi(cum),(pct>=0?'+':'')+pct.toFixed(2)+'%'];}
function drawGroupLabel(x,g,close,allGroups,sx,sy,W,H,padB,occupied){const anchorPrice=Number(g&&((g.anchor_price!=null)?g.anchor_price:g.price)||0),anchorVal=Number(g&&((g.anchor_value!=null)?g.anchor_value:g.total)||0);if(!(anchorPrice>0&&anchorVal>0))return;const lines=labelLinesForGroup(g,close,allGroups);const st=sideLabelStyle[g.side]||sideLabelStyle.long;const scale=normalizeLabelScale(labelScale),fontSize=Math.max(10,Math.round(12*scale)),lineHeight=Math.max(fontSize+1,Math.round(13*scale)),padX=Math.max(5,Math.round(5*scale)),padTop=Math.max(fontSize+2,Math.round(14*scale)),padBottom=Math.max(5,Math.round(6*scale));const prevFont=x.font;x.font='bold '+fontSize+'px sans-serif';let tw=0;for(const s of lines)tw=Math.max(tw,x.measureText(s).width);const bw=Math.ceil(tw+padX*2),bh=Math.ceil(padTop+lineHeight*(lines.length-1)+padBottom);const r=placeLabel(sx(anchorPrice),sy(anchorVal),bw,bh,W,H,padB,occupied);x.fillStyle=st.bg;x.strokeStyle=st.stroke;x.lineWidth=Math.max(1,Math.round(scale));x.fillRect(r.x,r.y,r.w,r.h);x.strokeRect(r.x,r.y,r.w,r.h);x.fillStyle=st.text;for(let i=0;i<lines.length;i++)x.fillText(lines[i],r.x+padX,r.y+padTop+i*lineHeight);x.font=prevFont;}
function drawTop3GroupLabels(x,groups,close,allGroups,sx,sy,W,H,padL,padR,padT,padB,occupied){
const layouts=[],sides=['long','short'],scale=normalizeLabelScale(labelScale),rowGap=Math.max(6,Math.round(7*scale)),firstRowY=Math.max(2,padT+20),plotBottom=H-padB;
for(const side of sides){
const sideGroups=groups.filter(g=>g.side===side).sort((a,b)=>Number(b.total||0)-Number(a.total||0)).slice(0,3);
if(!sideGroups.length)continue;
const scale=normalizeLabelScale(labelScale),fontSize=Math.max(10,Math.min(16,Math.round(12*scale))),lineHeight=Math.max(fontSize+1,Math.round(13*scale)),padX=Math.max(5,Math.round(5*scale)),padTop=Math.max(fontSize+2,Math.round(14*scale)),padBottom=Math.max(5,Math.round(6*scale));
const items=sideGroups.map((g,index)=>{const lines=labelLinesForGroup(g,close,allGroups);lines[0]='Top'+(index+1)+' '+lines[0];x.font='bold '+fontSize+'px sans-serif';let tw=0;for(const line of lines)tw=Math.max(tw,x.measureText(line).width);return{g:g,rank:index+1,lines:lines,bw:Math.ceil(tw+padX*2),bh:Math.ceil(padTop+lineHeight*(lines.length-1)+padBottom),padX:padX,padTop:padTop,lineHeight:lineHeight,fontSize:fontSize,scale:scale,st:sideLabelStyle[side]||sideLabelStyle.long};});
layouts.push(...items.map(item=>({item:item,anchorX:sx(Number(item.g.anchor_price!=null?item.g.anchor_price:item.g.price)),anchorY:sy(Number(item.g.anchor_value!=null?item.g.anchor_value:item.g.total))})));
}
if(close>0&&layouts.length){const markerX=sx(close),lastRowBottom=Math.max(...layouts.map(layout=>firstRowY+(layout.item.rank-1)*(layout.item.bh+rowGap)+layout.item.bh));if(markerX>=padL&&markerX<=W-padR)occupied.push({x:markerX-3,y:firstRowY,w:6,h:lastRowBottom-firstRowY});}
for(const layout of layouts){
const item=layout.item,anchorX=layout.anchorX,minX=padL+4,maxX=Math.max(minX,W-padR-4-item.bw),preferredX=Math.max(minX,Math.min(anchorX-item.bw/2,maxX)),rowY=firstRowY+(item.rank-1)*(item.bh+rowGap),candidates=[preferredX],shiftStep=Math.max(8,Math.round(10*scale));
for(let shift=shiftStep;shift<=maxX-minX;shift+=shiftStep){candidates.push(Math.max(minX,preferredX-shift),Math.min(maxX,preferredX+shift));}
let labelX=preferredX,bestScore=Infinity;
for(const candidate of candidates){
const rect={x:candidate,y:rowY,w:item.bw,h:item.bh};
const collisions=occupied.filter(other=>rectsOverlap(rect,other));
const coversAnchor=layout.anchorY>=rect.y&&layout.anchorY<=rect.y+rect.h&&layout.anchorX>=rect.x-2&&layout.anchorX<=rect.x+rect.w+2;
if(!collisions.length&&!coversAnchor){labelX=candidate;bestScore=-1;break;}
const overlapArea=collisions.reduce((total,other)=>total+Math.max(0,Math.min(rect.x+rect.w,other.x+other.w)-Math.max(rect.x,other.x))*Math.max(0,Math.min(rect.y+rect.h,other.y+other.h)-Math.max(rect.y,other.y)),0);
const score=overlapArea+(coversAnchor?1000000000:0);
if(score<bestScore){bestScore=score;labelX=candidate;}
}
const label={x:labelX,y:Math.min(rowY,Math.max(2,plotBottom-item.bh-2)),w:item.bw,h:item.bh};occupied.push(label);layout.label=label;
}
const prevFont=x.font;x.save();for(const layout of layouts){const item=layout.item,r=layout.label,ax=layout.anchorX,ay=layout.anchorY,edgeX=Math.max(r.x,Math.min(ax,r.x+r.w)),edgeY=ay<r.y?r.y:(ay>r.y+r.h?r.y+r.h:(ay-r.y<r.h/2?r.y:r.y+r.h));x.strokeStyle=item.st.line;x.lineWidth=Math.max(1,Math.round(item.scale));x.setLineDash([3,3]);x.beginPath();x.moveTo(edgeX,edgeY);x.lineTo(ax,ay);x.stroke();}x.setLineDash([]);for(const layout of layouts){const item=layout.item,r=layout.label;x.fillStyle=item.st.bg;x.strokeStyle=item.st.stroke;x.lineWidth=Math.max(1,Math.round(item.scale));x.fillRect(r.x,r.y,r.w,r.h);x.strokeRect(r.x,r.y,r.w,r.h);x.fillStyle=item.st.text;x.font='bold '+item.fontSize+'px sans-serif';for(let i=0;i<item.lines.length;i++)x.fillText(item.lines[i],r.x+item.padX,r.y+item.padTop+i*item.lineHeight);}x.restore();x.font=prevFont;
}
function drawCumulativeLine(x,series,sx,scy,by,side){
if(!series||series.length<2)return;
const st=sideCurveStyle[side]||sideCurveStyle.long;
const fillGrad=x.createLinearGradient(0,0,0,by);
fillGrad.addColorStop(0,st.fillTop);
fillGrad.addColorStop(1,st.fillBottom);
x.save();
x.beginPath();
x.moveTo(sx(series[0].price),by);
for(const point of series)x.lineTo(sx(point.price),scy(point.total));
x.lineTo(sx(series[series.length-1].price),by);
x.closePath();
x.fillStyle=fillGrad;
x.fill();
x.beginPath();
for(let i=0;i<series.length;i++){const point=series[i];if(i===0)x.moveTo(sx(point.price),scy(point.total));else x.lineTo(sx(point.price),scy(point.total));}
x.strokeStyle=st.stroke;
x.lineWidth=2.2;
x.stroke();
x.restore();
}
function drawWebDataSourceChart(x,W,H){
if(renderedBandControlsKey!==currentWindowKey())renderBandControls(currentWindowKey());
if(renderedLabelScaleValue!==labelScale)renderLabelSizeControls();
if(!renderedTop3ControlsKey||!renderedTop3ControlsKey.startsWith(currentWindowKey()+'|'))renderTop3Controls(currentWindowKey());
const stackBy=currentMap&&currentMap.stack_by==='exchange'?'exchange':'leverage';ensureStackLegend(currentMap&&currentMap.points,stackBy);
if(!currentMap||!currentMap.has_data||!(currentMap.points||[]).length){mapHoverMeta=null;x.fillStyle='#64748b';x.font='14px sans-serif';x.fillText('暂无有效抓取点位',20,24);return;}
const pts=currentMap.points||[],dimensionOrder=stackDimensionOrder(pts,stackBy),allGroups=buildStackGroups(pts,stackBy);const baseMin=Number(currentMap.range_low||Math.min(...pts.map(p=>Number(p.price||0))));const baseMax=Number(currentMap.range_high||Math.max(...pts.map(p=>Number(p.price||0))));const padL=70,padR=78,padT=40,padB=40,pw=W-padL-padR,ph=H-padT-padB,by=padT+ph;const close=Number(currentMap.current_price||0);
if(!(baseMax>baseMin)){mapHoverMeta=null;x.fillStyle='#64748b';x.font='14px sans-serif';x.fillText('价格区间无效',20,24);return;}
if(mapViewMin==null||mapViewMax==null||!(mapViewMax>mapViewMin)){mapViewMin=baseMin;mapViewMax=baseMax;}
[mapViewMin,mapViewMax]=clampMapView(mapViewMin,mapViewMax,baseMin,baseMax);
const minP=mapViewMin,maxP=mapViewMax,span=Math.max(1e-6,maxP-minP);const groups=sideGroupsForClose(allGroups,close).filter(g=>g.price>=minP&&g.price<=maxP);
if(!groups.length){mapHoverMeta={pw:pw,padL:padL,padR:padR,baseMin:baseMin,baseMax:baseMax};x.fillStyle='#64748b';x.font='14px sans-serif';x.fillText('当前缩放范围内暂无点位',20,24);return;}
const maxV=Math.max(1,...groups.map(g=>Number(g.total||0))),leftAxisMax=Math.max(1000000,maxV*1.1),leftGridStep=Math.max(1000000,Math.ceil(leftAxisMax/6000000)*1000000),leftAxis=resolveMapAxis(currentMap.left_axis,leftAxisMax,leftGridStep);const sx=v=>padL+((v-minP)/span)*pw,sy=v=>mapAxisY(leftAxis,v,padT,by),barBaseY=sy(0);
x.font='12px sans-serif';x.fillStyle='#475569';x.fillText('单笔',6,14);drawMapYAxis(x,leftAxis,'left',padT,by,padL,padR,W,true);
const priceCount=new Set(groups.map(g=>String(Number(g.price||0).toFixed(4)))).size||groups.length;const barW=Math.max(2,Math.min(10,pw/Math.max(80,priceCount*1.35)));
for(const g of groups){const px=sx(g.price);let acc=0;for(let i=0;i<dimensionOrder.length;i++){const dimension=dimensionOrder[i],val=Number((g.parts||{})[dimension]||0);if(!(val>0))continue;const y0=sy(acc),y1=sy(acc+val),h=Math.max(1,y0-y1),st=stackDimensionStyle(dimension,stackBy,i);x.fillStyle=st.fill;x.strokeStyle=st.stroke;x.fillRect(px-barW/2,y1,barW,h);x.strokeRect(px-barW/2,y1,barW,h);acc+=val;}const cum=cumulativeAmountFromClose(allGroups,g,close);const topY=sy(g.total);mapBarHoverMeta.push({x:px-barW/2-3,y:topY,w:barW+6,h:Math.max(8,barBaseY-topY),price:g.price,total:g.total,cumulative:cum,pct:close>0?((g.price-close)/close*100):0,side:g.side});}
const cumLong=buildCumulativeSeries(groups,'long',minP,maxP),cumShort=buildCumulativeSeries(groups,'short',minP,maxP);const maxCum=Math.max(0,...(cumLong.length?cumLong.map(it=>it.total):[0]),...(cumShort.length?cumShort.map(it=>it.total):[0]));
if(maxCum>0){const rightAxisMax=Math.max(1,maxCum*1.1),rightGridStep=niceAxisStep(rightAxisMax,6),rightAxis=resolveMapAxis(currentMap.right_axis,rightAxisMax,rightGridStep),scy=v=>mapAxisY(rightAxis,v,padT,by);x.fillStyle='#475569';x.fillText('累计',W-padR+8,14);drawMapYAxis(x,rightAxis,'right',padT,by,padL,padR,W,false);drawCumulativeLine(x,cumLong,sx,scy,by,'long');drawCumulativeLine(x,cumShort,sx,scy,by,'short');}
x.fillStyle='#64748b';for(let i=0;i<=6;i++){const p=minP+span*(i/6),px=sx(p),label=fmtPrice(p),lw=x.measureText(label).width;x.fillText(label,Math.max(padL,Math.min(px-lw/2,W-padR-lw)),H-10);}
const currentPriceLabel=drawCurrentPriceMarker(x,close,sx,padT,by,W);
const top3State=top3Visibility(currentWindowKey()),allTop3=topStackLabels(groups),labels=allTop3.filter(g=>!!top3State[String(g&&g.side||'').toLowerCase()==='short'?'short':'long']),top3Keys=new Set(labels.map(groupLabelKey)),bandLabels=buildBandLabelEntries(allGroups,close,minP,maxP).filter(g=>!top3Keys.has(groupLabelKey(g)));x.font='bold 12px sans-serif';
const occupied=[];if(currentPriceLabel)occupied.push(currentPriceLabel);drawTop3GroupLabels(x,labels,close,allGroups,sx,sy,W,H,padL,padR,padT,padB,occupied);for(const g of bandLabels)drawGroupLabel(x,g,close,allGroups,sx,sy,W,H,padB,occupied);
mapHoverMeta={pw:pw,padL:padL,padR:padR,baseMin:baseMin,baseMax:baseMax};
}
function drawCurrentPriceMarker(x,close,sx,padT,by,W){
if(!(close>0))return null;
const px=sx(close);
if(!(px>=0&&px<=W))return null;
const lineTop=padT+30;
const arrowTipY=padT+16;
const arrowBaseY=padT+28;
const arrowHalfW=5;
const label='最新价格:'+Number(close).toFixed(1);
let labelW=x.measureText(label).width;
let labelX=Math.max(6,Math.min(px-labelW/2,W-6-labelW));
const lineColor='#b91c1c';
const fillColor='rgba(255,255,255,0.96)';
x.save();
x.strokeStyle=lineColor;
x.fillStyle=lineColor;
x.lineWidth=2;
x.setLineDash([6,4]);
x.beginPath();
x.moveTo(px,lineTop);
x.lineTo(px,by);
x.stroke();
x.setLineDash([]);
x.beginPath();
x.moveTo(px,arrowTipY);
x.lineTo(px-arrowHalfW,arrowBaseY);
x.lineTo(px+arrowHalfW,arrowBaseY);
x.closePath();
x.fill();
x.fillStyle=fillColor;
x.fillRect(labelX-4,padT-1,labelW+8,16);
x.fillStyle='#374151';
x.font='12px sans-serif';
x.fillText(label,labelX,padT+11);
x.restore();
return{x:labelX-4,y:padT-1,w:labelW+8,h:16};
}
function clamp(v,a,b){return Math.max(a,Math.min(b,v));}
function resetMapView(){mapViewMin=null;mapViewMax=null;}
function clampMapView(minP,maxP,baseMin,baseMax){
const fullSpan=Math.max(1e-6,baseMax-baseMin);
const minSpan=Math.max(1e-4,fullSpan*0.08);
let span=Math.max(minSpan,maxP-minP);
span=Math.min(fullSpan,span);
let vMin=minP,vMax=vMin+span;
if(vMin<baseMin){vMin=baseMin;vMax=vMin+span;}
if(vMax>baseMax){vMax=baseMax;vMin=vMax-span;}
return [vMin,vMax];
}
function bindMapInteraction(){
const c=document.getElementById('cv');
if(!c||c.dataset.bound==='1')return;
c.dataset.bound='1';
c.style.cursor='grab';
c.style.touchAction='none';
c.addEventListener('pointerdown',e=>{if(e.button!==0||e.isPrimary===false||!mapHoverMeta)return;mapDrag=true;mapPointerId=e.pointerId;mapLastX=e.clientX;hideMapTip();c.style.cursor='grabbing';try{c.setPointerCapture(e.pointerId);}catch(_){}e.preventDefault();});
c.addEventListener('mousemove',e=>{if(mapDrag){hideMapTip();return;}const rect=c.getBoundingClientRect();const mx=e.clientX-rect.left,my=e.clientY-rect.top;let hit=null;for(const it of mapBarHoverMeta){if(mx>=it.x&&mx<=it.x+it.w&&my>=it.y&&my<=it.y+it.h){hit=it;break;}}if(hit)showMapTip(hit,e);else hideMapTip();});
c.addEventListener('mouseleave',()=>{hideMapTip();});
const finishMapDrag=e=>{if(mapPointerId==null||e.pointerId!==mapPointerId)return;mapDrag=false;mapPointerId=null;c.style.cursor='grab';};
c.addEventListener('lostpointercapture',finishMapDrag);
window.addEventListener('pointerup',finishMapDrag);
window.addEventListener('pointercancel',finishMapDrag);
window.addEventListener('pointermove',e=>{
if(!mapDrag||e.pointerId!==mapPointerId||!mapHoverMeta||mapViewMin==null||mapViewMax==null)return;
const s=mapHoverMeta;
const pw=s.pw||1;
if(!(pw>0))return;
const dx=e.clientX-mapLastX;
mapLastX=e.clientX;
let vMin=mapViewMin-(dx/pw)*(mapViewMax-mapViewMin);
let vMax=mapViewMax-(dx/pw)*(mapViewMax-mapViewMin);
[vMin,vMax]=clampMapView(vMin,vMax,s.baseMin,s.baseMax);
mapViewMin=vMin;
mapViewMax=vMax;
draw();
});
c.addEventListener('wheel',e=>{
if(!mapHoverMeta)return;
e.preventDefault();
hideMapTip();
const s=mapHoverMeta;
const rect=c.getBoundingClientRect();
const pw=s.pw||Math.max(1,rect.width-(s.padL||70)-(s.padR||20));
if(!(pw>0))return;
const baseMin=s.baseMin,baseMax=s.baseMax;
const curMin=(mapViewMin==null?baseMin:mapViewMin);
const curMax=(mapViewMax==null?baseMax:mapViewMax);
let span=Math.max(1e-6,curMax-curMin);
const ratio=clamp((e.clientX-rect.left-(s.padL||70))/pw,0,1);
const focus=curMin+span*ratio;
const isPan=Math.abs(e.deltaX)>Math.abs(e.deltaY)||e.shiftKey;
if(isPan){
const d=(Math.abs(e.deltaX)>0?e.deltaX:e.deltaY);
let vMin=curMin-(d/pw)*span;
let vMax=curMax-(d/pw)*span;
[vMin,vMax]=clampMapView(vMin,vMax,baseMin,baseMax);
mapViewMin=vMin;
mapViewMax=vMax;
}else{
const full=Math.max(1e-6,baseMax-baseMin);
const nextSpan=clamp(span*(e.deltaY<0?0.88:1.14),full*0.08,full);
let vMin=focus-nextSpan*ratio;
let vMax=vMin+nextSpan;
[vMin,vMax]=clampMapView(vMin,vMax,baseMin,baseMax);
mapViewMin=vMin;
mapViewMax=vMax;
}
draw();
},{passive:false});
}
let localStepLogs=[];
function fmtLogClock(ts){if(!ts)return '--:--:--';return new Date(ts).toLocaleTimeString('zh-CN',{hour12:false});}
function logLabel(result){if(result==='success')return '成功';if(result==='failed')return '失败';return '进行中';}
function mergeStepLogs(serverLogs){const seen=new Set();const out=[];for(const it of [...localStepLogs,...(serverLogs||[])]){const key=[it.ts,it.step,it.result,it.detail].join('|');if(seen.has(key))continue;seen.add(key);out.push(it);}return out;}
(function addWebDataSourceSymbolPicker(){const top=document.querySelector('#chartToolbar .chart-toolbar-top');if(!top)return;const label=document.createElement('label');label.textContent='币种';label.style.cssText='display:flex;align-items:center;gap:6px;margin-right:8px;font-size:13px';const select=document.createElement('select');select.id='webDataSourceSymbol';select.setAttribute('aria-label','清算地图币种');select.innerHTML='<option value="ETH">ETH</option><option value="BTC">BTC</option>';select.style.cssText='padding:6px 10px;border:1px solid var(--line,#cbd5e1);border-radius:8px;background:var(--panel-bg,#fff);color:var(--text,#0f172a)';label.appendChild(select);const windows=top.querySelector('.window-switch');top.insertBefore(label,windows||top.firstChild);const title=document.querySelector('.chart-head-main strong');const setTitle=symbol=>{if(title)title.textContent=symbol+' 页面数据源清算地图';};fetch('/api/webdatasource/status').then(r=>r.json()).then(d=>{if(d&&['ETH','BTC'].includes(String(d.symbol||'').toUpperCase()))select.value=String(d.symbol).toUpperCase();setTitle(select.value);}).catch(()=>{});select.addEventListener('change',async()=>{const symbol=select.value;setTitle(symbol);const msg=document.getElementById('saveMsg');if(msg)msg.textContent='正在切换 '+symbol+' 数据源...';const r=await fetch('/api/webdatasource/symbol',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({symbol})});if(!r.ok){if(msg)msg.textContent='币种切换失败: '+await r.text();return;}if(msg)msg.textContent='已切换到 '+symbol+'，点击“立即抓取”更新数据';currentMap=null;resetMapView();loadMap();});})();
function renderStepLogs(serverLogs,currentAction){const box=document.getElementById('stepLog');if(!box)return;const logs=mergeStepLogs(serverLogs);if(!logs.length){box.textContent=currentAction?('当前步骤: '+currentAction):'等待抓取日志...';return;}box.textContent=logs.map(it=>'['+fmtLogClock(it.ts)+'] ['+logLabel(it.result)+'] '+String(it.step||'-')+(it.detail?(' | '+String(it.detail)):'')).join('\n')+(currentAction?('\n['+fmtLogClock(Date.now())+'] [进行中] 当前步骤 | '+currentAction):'');box.scrollTop=box.scrollHeight;}
function cleanPathValue(v){let s=String(v||'').trim();for(let i=0;i<3;i++){s=s.replace(/\\"/g,'"').trim();if(s.length>=2&&((s[0]==='"'&&s[s.length-1]==='"')||(s[0]==="'"&&s[s.length-1]==="'"))){s=s.slice(1,-1).trim();continue;}break;}return s;}
function cleanPathInput(id){const el=document.getElementById(id);if(!el)return '';const v=cleanPathValue(el.value);el.value=v;return v;}
const settingDirty={intervalMin:false,timeoutSec:false,chromePath:false,profileDir:false};
function setSettingValue(id,value,clean){const el=document.getElementById(id);if(!el||settingDirty[id])return;el.value=clean?cleanPathValue(value):value;}
async function loadStatus(){const d=await fetch('/api/webdatasource/status').then(r=>r.json()).catch(()=>null);if(!d)return;setSettingValue('intervalMin',d.interval_min||60,false);setSettingValue('timeoutSec',d.timeout_sec||60,false);setSettingValue('chromePath',d.chrome_path,true);setSettingValue('profileDir',d.profile_dir,true);document.getElementById('statusBox').textContent='运行中: '+(d.running?'是':'否')+' | 默认间隔 '+(d.interval_min||60)+' 分钟 | 下次抓取 '+fmtTime(d.next_run_ts)+' | 超时 '+(d.timeout_sec||60)+' 秒 | 当前步骤 '+(d.running?(d.current_action||'-'):'-')+' | 最近成功 '+fmtTime(d.last_success_ts)+' | 最近错误 '+(d.last_error||'-');document.getElementById('runState').textContent=d.running?'抓取中':'空闲';renderStepLogs(d.step_logs||[],d.running?(d.current_action||''):'');const body=document.getElementById('runsBody');body.innerHTML='';for(const it of (d.recent_runs||[])){const err=escHTML(it.error_message||'-');const tr=document.createElement('tr');tr.innerHTML='<td>'+it.id+'</td><td>'+it.window_days+'天</td><td>'+escHTML(it.status)+'</td><td>'+it.records_count+'</td><td>'+fmtTime(it.started_at)+'</td><td title="'+err+'">'+err+'</td>';body.appendChild(tr);}return d;}
async function saveSettings(){const body={interval_min:Number(document.getElementById('intervalMin').value||60),timeout_sec:Number(document.getElementById('timeoutSec').value||60),chrome_path:cleanPathInput('chromePath'),profile_dir:cleanPathInput('profileDir')};const r=await fetch('/api/webdatasource/settings',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});document.getElementById('saveMsg').textContent=r.ok?'保存成功':'保存失败';if(r.ok){Object.keys(settingDirty).forEach(k=>settingDirty[k]=false);}loadStatus();}
async function initSession(){const msg=document.getElementById('saveMsg');localStepLogs=[{ts:Date.now(),step:'点击“初始抓取”',result:'success',detail:'正在打开 Coinglass 登录页并等待 90 秒'}];renderStepLogs([], '正在打开登录会话');const r=await fetch('/api/webdatasource/init',{method:'POST'});if(!r.ok){msg.textContent='初始化失败: '+await r.text();localStepLogs.push({ts:Date.now(),step:'点击“初始抓取”',result:'failed',detail:'服务器拒绝执行'});await loadStatus();return;}const ret=await r.json().catch(()=>({timeout_sec:90}));const timeoutSec=Math.max(90,Number(ret.timeout_sec||90));msg.textContent='Chrome 已打开，请在 '+timeoutSec+' 秒内登录 Coinglass，关闭前会自动保留 session';for(let i=0;i<timeoutSec+40;i++){await new Promise(res=>setTimeout(res,1000));const d=await loadStatus();if(!d)continue;if(!d.running){msg.textContent=d.last_error?('初始化失败: '+d.last_error):'初始抓取完成，Coinglass session 已保存';return;}}msg.textContent='初始化仍在进行，请稍后查看状态';}
async function runNow(){const raw=document.getElementById('runWindow').value;const body=raw?{window_days:Number(raw)}:{};const msg=document.getElementById('saveMsg');localStepLogs=[{ts:Date.now(),step:'点击“立刻抓取”',result:'success',detail:'已发送抓取请求'}];renderStepLogs([], '正在发送抓取请求');const r=await fetch('/api/webdatasource/run',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});if(!r.ok){msg.textContent='触发失败: '+await r.text();localStepLogs.push({ts:Date.now(),step:'点击“立刻抓取”',result:'failed',detail:'服务器拒绝执行'});await loadStatus();return;}msg.textContent='已触发，等待结果...';for(let i=0;i<120;i++){await new Promise(res=>setTimeout(res,1000));const d=await loadStatus();if(!d)continue;if(!d.running){const lr=d.last_run||{};if(String(lr.status)==='success'&&Number(lr.records_count||0)>0){msg.textContent='抓取成功: '+lr.records_count+' 条';loadMap();}else{msg.textContent='抓取失败: '+(lr.error_message||d.last_error||('记录数 '+(lr.records_count||0)));}return;}}msg.textContent='抓取仍在进行，请稍后查看最近运行';}
function draw(){
const c=document.getElementById('cv'),x=c.getContext('2d');const rect=c.getBoundingClientRect(),dpr=window.devicePixelRatio||1;const W=Math.max(760,Math.floor(rect.width)),H=Math.max(420,Math.floor(rect.height));c.width=W*dpr;c.height=H*dpr;x.setTransform(dpr,0,0,dpr,0,0);x.clearRect(0,0,W,H);x.fillStyle=(getComputedStyle(document.documentElement).getPropertyValue('--panel-bg').trim()||'#fff');x.fillRect(0,0,W,H);mapBarHoverMeta=[];hideMapTip();
drawWebDataSourceChart(x,W,H);drawMapCalculationGuides();
}
async function loadMap(onlyIfChanged){const window=document.getElementById('windowSel').value;syncWindowButtons(window);saveSharedWindowDays(window==='30d'?30:(window==='7d'?7:(window==='1d'?1:null)));if(mapWindowKey!==window){resetMapView();mapWindowKey=window;}const d=await fetch('/api/webdatasource/map?window='+encodeURIComponent(window)).then(r=>r.json()).catch(()=>null);if(window!==document.getElementById('windowSel').value)return;if(onlyIfChanged&&d&&currentMap&&d.window===currentMap.window){const nextID=Number(d.snapshot&&d.snapshot.id||0),currentID=Number(currentMap.snapshot&&currentMap.snapshot.id||0);if((nextID>0&&nextID===currentID)||(!(nextID>0&&currentID>0)&&Number(d.generated_at||0)<=Number(currentMap.generated_at||0)))return;}currentMap=d;renderMapCalculation(d);if(!d||!d.has_data||!(d.points||[]).length){document.getElementById('chartMeta').textContent='暂无有效抓取点位'+(d&&d.last_error?(' | 最近错误: '+d.last_error):'');document.getElementById('cardWindow').textContent=window.toUpperCase();document.getElementById('cardLong').textContent='-';document.getElementById('cardShort').textContent='-';document.getElementById('cardTime').textContent='-';draw();return;}document.getElementById('chartMeta').textContent='窗口 '+window.toUpperCase()+' | 价格区间 '+fmtPrice(d.range_low)+' - '+fmtPrice(d.range_high);document.getElementById('cardWindow').textContent=window.toUpperCase();document.getElementById('cardLong').textContent=fmtAmt(d.long_total);document.getElementById('cardShort').textContent=fmtAmt(d.short_total);document.getElementById('cardTime').textContent=fmtTime(d.generated_at);draw();}
async function doUpgrade(event){if(event)event.preventDefault();const link=event&&event.currentTarget?event.currentTarget:null;const oldText=link?link.textContent:'';if(link)link.textContent='升级中...';try{const r=await fetch('/api/upgrade/pull',{method:'POST'});const d=await r.json().catch(()=>({}));if(!r.ok||d.error){alert('触发失败: '+String(d.error||('HTTP '+r.status)));return false;}alert('已触发升级，请稍后刷新页面查看版本信息');return false;}catch(err){alert('触发失败: '+String(err&&err.message?err.message:err));return false;}finally{if(link)link.textContent=oldText||'升级';}}
window.addEventListener('resize',draw);bindMapInteraction();['intervalMin','timeoutSec','chromePath','profileDir'].forEach(id=>{const el=document.getElementById(id);if(el)el.addEventListener('input',()=>{settingDirty[id]=true;});});['chromePath','profileDir'].forEach(id=>{const el=document.getElementById(id);if(el)el.addEventListener('blur',()=>cleanPathInput(id));});initTheme();const windowSelEl=document.getElementById('windowSel');const sharedWindowDays=loadSharedWindowDays();const initialWindow=sharedWindowDays===1?'1d':(sharedWindowDays===7?'7d':'30d');if(windowSelEl)windowSelEl.value=initialWindow;syncWindowButtons(initialWindow);saveSharedWindowDays(initialWindow==='30d'?30:(initialWindow==='7d'?7:1));renderLabelSizeControls();renderTop3Controls(currentWindowKey());renderBandControls(currentWindowKey());loadStatus();loadMap();(async()=>{try{const r=await fetch('/api/version');const v=await r.json();const el=document.getElementById('globalFooter');if(el)el.textContent='Code by Yuhao@jiansutech.com - '+(v.commit_time||'-')+' - '+(v.commit_id||'-')+' - '+(v.branch||'-');}catch(_){}})();setInterval(loadStatus,2000);setInterval(()=>loadMap(true),15000);
</script></body></html>`
