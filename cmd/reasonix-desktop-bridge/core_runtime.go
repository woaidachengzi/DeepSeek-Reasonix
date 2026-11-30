package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	goRuntime "runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"reasonix/internal/agent"
	"reasonix/internal/boot"
	appconfig "reasonix/internal/config"
	"reasonix/internal/control"
	"reasonix/internal/desktopbridge"
	"reasonix/internal/desktopbridge/sessionpath"
	"reasonix/internal/desktopterminal"
	"reasonix/internal/event"
	"reasonix/internal/fileref"
	"reasonix/internal/guardian"
	"reasonix/internal/imagepreview"
	"reasonix/internal/mcpdiag"
	"reasonix/internal/mcplaunch"
	"reasonix/internal/netclient"
	"reasonix/internal/pathidentity"
	"reasonix/internal/pinnedcontext"
	"reasonix/internal/plugin"
	"reasonix/internal/provider"
	"reasonix/internal/sessionarchive"
	"reasonix/internal/sessioncontext"
	"reasonix/internal/sessionidentity"
	sessionstore "reasonix/internal/store"
)

// A registered identity must never be reused as an empty session merely
// because its transcript is absent. These errors keep the existing conflict
// HTTP status while allowing the host to explain the lifecycle reason.
var ErrKnownSessionMissing = fmt.Errorf("%w: registered transcript is missing", desktopbridge.ErrSessionConflict)
var ErrKnownSessionDeleting = fmt.Errorf("%w: session deletion is in progress", desktopbridge.ErrSessionConflict)
var ErrKnownSessionDeleted = fmt.Errorf("%w: session was deleted", desktopbridge.ErrSessionConflict)

const desktopChartOutputPolicy = `Desktop chart output: Analysis centered on a trend, shape, computed indicator, time series, or numerical comparison includes an explanatory inline chart when reliable data or extracted turning points are available. The chart is part of completing that analysis. Deliver it after a brief conclusion before offering optional follow-up work.
For an updated analysis, verify the data's as-of date against the requested period and the current session date. Distinguish provisional observations from completed ones. Compute derived series from the same timestamped source and record their parameters, units, and missing values. Preserve the analytical structure in the chart, including relevant source and computed series, interval bands, key points, and aligned panels for quantities with different units. Use the actual time coordinates. Choose a plotting method that can represent these elements clearly.
Prefer a suitable chart already produced by a tool or skill. Embed a supported chart file using Markdown image syntax, for example ![Wave analysis](reports/chart.png), with a path inside the current workspace. PNG, JPEG, WebP, and GIF previews are supported. Use native local SVG preview when the host advertises that capability. On raster-only hosts, export a PNG preview from an SVG or HTML chart using an available exporter. Include an original-file link with an absolute file URL, for example [Original chart](file:///absolute/workspace/reports/chart.svg). Verify that the referenced files exist and contain the chart. A path in prose or inline code does not display an image. If a supported preview cannot be produced, provide a working original-file link and explain the preview limitation.
For a simple trend or comparison that Mermaid can represent completely, a fenced mermaid xychart-beta block is suitable. For turning-point-only data, label the chart as a turning-point schematic and explain that equally spaced categories do not represent elapsed time. Show only available values and disclose gaps and provisional points. An uncertain interpretation or incomplete history still permits plotting the known data. Before delivering a generated image, inspect the final preview with view_image when available, check the plotted values against the calculations, and correct unreadable labels, missing series, clipping, or excessive whitespace. Omit the chart when usable data is absent or the user or workspace explicitly requests another format.`

const desktopSVGPreviewPolicy = `Native local SVG chart preview is available on this host. Create a self-contained static SVG with a finite viewBox, explicit background and contrasting colors, basic shapes, paths, groups, and text. For a detailed chart, use a canvas around 1200 units wide with readable text and adequate margins. Use presentation attributes or simple inline styles. Embed it directly using Markdown image syntax, for example ![Indicator analysis](reports/chart.svg). The host renders the local SVG to a bounded PNG preview, preserving its aspect ratio. view_image can inspect the same SVG through this native renderer. External resources, scripts, embedded images, filters, defs, clip paths, style blocks, use elements, scale, and matrix transforms are unsupported. This capability permits charts without installing plotting libraries or SVG conversion programs.`

const desktopChartTurnReminder = `Apply the desktop chart output requirements to this request, even if earlier replies in this conversation were text-only. When the answer analyzes a trend, shape, computed indicator, time series, or numerical comparison and usable data is available, produce and inspect an explanatory chart, then embed it in the answer with Markdown image syntax and an original-file link. A table, ASCII sketch, bare file path, or offer to draw later does not deliver the chart. Use an existing suitable artifact or create a supported local preview with the available tools. Keep this work within the current request. Respect an explicit user or workspace request for another format; when data or rendering is unavailable, explain the concrete limitation.`

// controllerFactory builds the established Go core only after a bridge client
// opens a session. It lives with the host because the layering rule keeps
// internal/desktopbridge free of boot and control imports.
type controllerFactory struct {
	base               boot.Options
	events             *desktopbridge.EventStream
	ownedEvents        *desktopbridge.OwnedEventStream
	startTerminal      desktopterminal.ProcessStarter
	newTerminalManager terminalManagerFactory
}

func newControllerFactory(events *desktopbridge.EventStream) *controllerFactory {
	return &controllerFactory{events: events}
}

func (f *controllerFactory) options(request desktopbridge.OpenRequest) (boot.Options, *bridgeLifecycleSink, error) {
	opts := f.base
	opts.DefaultSystemPromptAddendum = desktopChartOutputPolicy
	opts.DefaultTurnPromptAddendum = desktopChartTurnReminder
	if imagepreview.LocalSVGAvailable() {
		opts.DefaultSystemPromptAddendum += "\n\n" + desktopSVGPreviewPolicy
	}
	opts.WorkspaceRoot = request.WorkspaceRoot
	if strings.TrimSpace(opts.WorkspaceRoot) == "" {
		// Global sessions share the profile's stable workspace, as in Wails.
		// Never expose the sidecar's incidental launch directory as a project.
		root, err := previewGlobalWorkspace()
		if err != nil {
			return boot.Options{}, nil, err
		}
		opts.WorkspaceRoot = root
	}
	opts.PinnedContextLoader = pinnedcontext.Loader(opts.WorkspaceRoot, nil)
	opts.Model = strings.TrimSpace(request.ModelRef)
	// Saved reasoning choices must never cross model boundaries. Explicit choices
	// (including auto) take precedence; settings refresh/reopen inherit metadata.
	sessionDir := opts.SessionDir
	if sessionDir == "" {
		sessionDir = appconfig.SessionDir()
	}
	if path, err := bridgeSessionPath(sessionDir, request.SessionID); err == nil {
		meta, exists, loadErr := agent.LoadBranchMeta(path)
		if loadErr != nil {
			return boot.Options{}, nil, loadErr
		}
		if exists && meta.ReasoningModel != "" && meta.ReasoningEffort != nil && request.Effort == nil && (opts.Model == "" || opts.Model == meta.ReasoningModel) {
			opts.Model = meta.ReasoningModel
			opts.EffortOverride = meta.ReasoningEffort
		}
	}
	if request.Effort != nil {
		opts.EffortOverride = request.Effort
	}
	{
		cfg, err := appconfig.LoadModelRuntimeSnapshot(opts.WorkspaceRoot, opts.Model)
		if err != nil {
			return boot.Options{}, nil, err
		}
		// Desktop startup uses the same access-aware fallback as Wails. The
		// CLI intentionally preserves an unknown default for its setup error;
		// that policy must not prevent opening saved desktop conversations.
		appconfig.NormalizeLegacyMimoCustomProvidersForRefs(cfg, cfg.DefaultModel, opts.Model)
		// A removed saved reasoning model is also an implicit restore, not
		// a new user selection. Do not carry its effort into the replacement.
		if opts.Model != "" && strings.TrimSpace(request.ModelRef) == "" {
			entry, available := cfg.ResolveModel(opts.Model)
			if !available || !providerAccessAllowed(cfg.Desktop.ProviderAccess, entry.Name) {
				opts.Model = ""
				if request.Effort == nil {
					opts.EffortOverride = nil
				}
			}
		}
		if opts.Model == "" {
			ref, _, available := cfg.ResolveDesktopNewSessionModel()
			if !available {
				return boot.Options{}, nil, boot.ErrUnknownModel
			}
			opts.Model = ref
		}
		ref := opts.Model
		entry, ok := cfg.ResolveModel(ref)
		if !ok || !providerAccessAllowed(cfg.Desktop.ProviderAccess, entry.Name) {
			return boot.Options{}, nil, boot.ErrUnknownModel
		}
		if opts.EffortOverride != nil {
			level := *opts.EffortOverride
			if level == "" {
				level = "auto"
			}
			normalized, err := appconfig.NormalizeEffort(entry, level)
			if err != nil {
				return boot.Options{}, nil, err
			}
			opts.EffortOverride = &normalized
		}
	}
	if f.events != nil {
		opts.Sink = f.events.Sink(request.SessionID)
	} else if opts.Sink == nil {
		opts.Sink = event.Discard
	}
	lifecycleSink := newBridgeLifecycleSink(opts.Sink, request.SessionID)
	if f.events != nil {
		lifecycleSink.runningWorkChanged = func() { f.events.RunningWorkChanged(request.SessionID) }
	}
	if f.ownedEvents != nil {
		lifecycleSink.ownedSource = f.ownedEvents.NewSource()
	}
	lifecycleSink.modelTimings = &modelTimingBuffer{}
	opts.ModelTimingObserver = lifecycleSink.modelTimings.add
	workspace := opts.WorkspaceRoot
	opts.FinalArtifactCheck = func(ctx context.Context, answer string) error {
		return desktopbridge.ValidateImageDelivery(ctx, workspace, answer)
	}
	opts.Sink = lifecycleSink
	if strings.TrimSpace(opts.StatsSource) == "" {
		opts.StatsSource = "desktop-tauri"
	}
	return opts, lifecycleSink, nil
}

func (f *controllerFactory) ValidateOpen(request desktopbridge.OpenRequest) error {
	if archived, err := sessionarchive.Contains(sessionArchivePath(), request.SessionID); err != nil {
		return err
	} else if archived {
		return fmt.Errorf("%w: conversation is archived; restore it first", desktopbridge.ErrSessionConflict)
	}
	return nil
}

func (f *controllerFactory) Open(ctx context.Context, request desktopbridge.OpenRequest) (desktopbridge.Runtime, error) {
	if err := f.ValidateOpen(request); err != nil {
		return nil, err
	}
	opts, lifecycleSink, err := f.options(request)
	if err != nil {
		return nil, err
	}
	// Zero means use each agent's resolved construction-time setting until
	// the host publishes a preference change. All root/planner reads share it;
	// new children snapshot the value without changing already running children.
	liveCompactRatio := newLiveCompactionSettings(opts.WorkspaceRoot)
	opts.CompactRatioSource = liveCompactRatio.ratio
	controller, err := boot.Build(ctx, opts)
	if err != nil {
		return nil, errors.Join(err, lifecycleSink.Close())
	}
	if err := resumeBridgeSession(ctx, controller, request.SessionID, request.WorkspaceRoot); err != nil {
		controller.Close()
		return nil, errors.Join(err, lifecycleSink.Close())
	}
	initializeBridgeApproval(controller, request.SessionID)
	runtime := &controllerRuntime{modelTimings: lifecycleSink.modelTimings, controller: controller, sessionID: request.SessionID, lifecycleSink: lifecycleSink, effort: selectedBridgeEffort(opts), terminalEvents: f.events, startTerminal: f.startTerminal, newTerminalManager: f.newTerminalManager, liveCompactRatio: liveCompactRatio}
	if err := persistBridgeReasoning(controller, runtime.effort); err != nil {
		controller.Close()
		return nil, errors.Join(err, lifecycleSink.Close())
	}
	runtime.startTurnSnapshotMonitor()
	return runtime, nil
}

type bridgeLifecycleSink struct {
	modelTimings       *modelTimingBuffer
	inner              event.Sink
	sessionID          string
	sessionPath        string
	identityPath       string
	mu                 sync.Mutex
	identities         *sessionidentity.Store
	markedReady        bool
	ownedSource        *desktopbridge.OwnedEventSource
	runningWorkChanged func()
}

func newBridgeLifecycleSink(inner event.Sink, sessionID string) *bridgeLifecycleSink {
	sessionPath, err := bridgeSessionPath(appconfig.SessionDir(), sessionID)
	if err != nil || appconfig.DesktopSessionIdentityPath() == "" {
		return &bridgeLifecycleSink{inner: inner}
	}
	return &bridgeLifecycleSink{
		inner: inner, sessionID: sessionID, sessionPath: sessionPath,
		identityPath: appconfig.DesktopSessionIdentityPath(),
	}
}

func (s *bridgeLifecycleSink) RuntimeStateChanged(snapshot event.RuntimeStateSnapshot) {
	event.PublishRuntimeState(s.inner, snapshot)
}

func (s *bridgeLifecycleSink) Emit(input event.Event) {
	if s.modelTimings != nil && input.Kind == event.ToolResult && (input.Tool.EndedAt > 0 || input.Tool.DurationMs > 0) {
		s.modelTimings.add(provider.ModelTiming{Stage: "tool_execution", ElapsedUS: input.Tool.DurationMs * 1000})
	}
	if s.ownedSource != nil {
		s.ownedSource.Emit(input)
	}
	if s.inner != nil {
		s.inner.Emit(input)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.markedReady {
		return
	}
	info, err := os.Lstat(s.sessionPath)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	if s.identities == nil {
		identities, err := sessionidentity.Open(context.Background(), s.identityPath, appconfig.SessionProfileRoot())
		if err != nil {
			return
		}
		s.identities = identities
	}
	err = s.identities.MarkReady(context.Background(), s.sessionID, s.sessionPath)
	if err == nil {
		s.markedReady = true
	}
}

func (s *bridgeLifecycleSink) Close() error {
	if s == nil {
		return nil
	}
	if s.ownedSource != nil {
		s.ownedSource.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identities == nil {
		return nil
	}
	err := s.identities.Close()
	s.identities = nil
	return err
}

// resumeBridgeSession gives a bridge ID one deterministic transcript path.
// Existing Wails sessions are intentionally not discovered or migrated here:
// a Tauri preview creates its own explicitly named session on first open and
// can only resume the same ID it created earlier.
func resumeBridgeSession(ctx context.Context, controller *control.Controller, sessionID, workspaceRoot string) error {
	path, err := bridgeSessionPath(controller.SessionDir(), sessionID)
	if err != nil {
		return err
	}

	identityPath := appconfig.DesktopSessionIdentityPath()
	if appconfig.SessionDir() == "" || identityPath == "" ||
		pathidentity.Canonical(appconfig.SessionDir()) != pathidentity.Canonical(controller.SessionDir()) {
		return resumeUncataloguedBridgeSession(controller, path)
	}

	identities, err := sessionidentity.Open(ctx, identityPath, filepath.Dir(controller.SessionDir()))
	if err != nil {
		return fmt.Errorf("open session identity store: %w", err)
	}
	defer identities.Close()

	record, registered, err := identities.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("read session identity: %w", err)
	}
	if registered && pathidentity.Canonical(record.Path) != pathidentity.Canonical(path) {
		return fmt.Errorf("%w: %s", sessionidentity.ErrPathChanged, sessionID)
	}
	if registered {
		switch record.State {
		case sessionidentity.StateMissing:
			return fmt.Errorf("%w: %s", ErrKnownSessionMissing, sessionID)
		case sessionidentity.StateDeleting:
			return fmt.Errorf("%w: %s", ErrKnownSessionDeleting, sessionID)
		case sessionidentity.StateDeleted:
			return fmt.Errorf("%w: %s", ErrKnownSessionDeleted, sessionID)
		case sessionidentity.StateReserved, sessionidentity.StateReady:
		default:
			return fmt.Errorf("%w: session %s has unknown state %q", desktopbridge.ErrSessionConflict, sessionID, record.State)
		}
		if err := identities.CheckTranscriptPathUnique(ctx, sessionID, path); err != nil {
			return fmt.Errorf("check desktop bridge session path ownership: %w", bridgeIdentityConflict(err))
		}
	}

	transcriptInfo, statErr := os.Lstat(path)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("inspect desktop bridge transcript: %w", statErr)
	}
	transcriptExists := statErr == nil
	if transcriptExists && !transcriptInfo.Mode().IsRegular() {
		return fmt.Errorf("%w: session transcript is not a regular file", desktopbridge.ErrSessionConflict)
	}
	if registered && record.State == sessionidentity.StateReady && !transcriptExists {
		if err := identities.MarkMissing(ctx, sessionID, path); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s", ErrKnownSessionMissing, sessionID)
	}
	if registered && record.State == sessionidentity.StateReserved && !transcriptExists {
		if err := recoverBridgeManualTitleRename(ctx, identities, sessionID, path); err != nil {
			return fmt.Errorf("recover desktop bridge session title: %w", err)
		}
		controller.SetFreshSessionPath(path)
		return nil
	}
	if !registered && !transcriptExists {
		residue, err := hasBridgeSessionResidue(path)
		if err != nil {
			return err
		}
		if residue {
			return fmt.Errorf("%w: unregistered session files remain for %s", desktopbridge.ErrSessionConflict, sessionID)
		}
		if err := os.MkdirAll(controller.SessionDir(), 0o700); err != nil {
			return fmt.Errorf("create desktop bridge session directory: %w", err)
		}
		if err := identities.Reserve(ctx, controller.SessionDir(), sessionidentity.Candidate{
			ID: sessionID, Path: path, WorkspaceRoot: workspaceRoot,
		}); err != nil {
			return fmt.Errorf("reserve desktop bridge session: %w", bridgeIdentityConflict(err))
		}
		controller.SetFreshSessionPath(path)
		return nil
	}

	loaded, err := agent.LoadSession(path)
	if err != nil {
		return fmt.Errorf("load desktop bridge session: %w", err)
	}
	if registered {
		if err := recoverBridgeManualTitleRename(ctx, identities, sessionID, path); err != nil {
			return fmt.Errorf("recover desktop bridge session title: %w", err)
		}
	}
	if registered && record.State == sessionidentity.StateReserved {
		if err := identities.MarkReady(ctx, sessionID, path); err != nil {
			return bridgeIdentityConflict(err)
		}
	}
	if !registered {
		meta, _, _ := agent.LoadBranchMeta(path)
		if err := identities.Import(ctx, controller.SessionDir(), []sessionidentity.Candidate{{
			ID: sessionID, Path: path, WorkspaceRoot: workspaceRoot, Title: meta.CustomTitle,
		}}); err != nil {
			return fmt.Errorf("register existing desktop bridge session: %w", bridgeIdentityConflict(err))
		}
	}
	controller.Resume(loaded, path)
	return nil
}

func bridgeIdentityConflict(err error) error {
	if errors.Is(err, sessionidentity.ErrTranscriptPathConflict) {
		return fmt.Errorf("%w: %w", desktopbridge.ErrSessionConflict, err)
	}
	return err
}

func recoverBridgeManualTitleRename(ctx context.Context, identities *sessionidentity.Store, sessionID, path string) error {
	intent, pending, err := identities.PendingManualTitleRename(ctx, sessionID)
	if err != nil || !pending {
		return err
	}
	if filepath.Clean(intent.Path) != filepath.Clean(path) {
		return sessionidentity.ErrPathChanged
	}
	metaPath := sessionstore.SessionMeta(path)
	info, err := os.Lstat(metaPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect session title metadata: %w", err)
	}
	sidecarTitle := ""
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: session title metadata is not a regular file", desktopbridge.ErrSessionConflict)
		}
		meta, exists, loadErr := agent.LoadBranchMeta(path)
		if loadErr != nil || !exists {
			return fmt.Errorf("%w: session title metadata is unavailable", desktopbridge.ErrSessionConflict)
		}
		sidecarTitle = meta.CustomTitle
	}
	switch sidecarTitle {
	case intent.NewTitle:
		return identities.CommitManualTitleRename(ctx, sessionID, path)
	case intent.PreviousSidecarTitle:
		return identities.AbandonManualTitleRename(ctx, sessionID, intent.ExpectedRevision)
	default:
		return fmt.Errorf("%w: session title metadata changed during pending rename", desktopbridge.ErrSessionConflict)
	}
}

func resumeUncataloguedBridgeSession(controller *control.Controller, path string) error {
	loaded, err := agent.LoadSession(path)
	if errors.Is(err, os.ErrNotExist) {
		residue, residueErr := hasBridgeSessionResidue(path)
		if residueErr != nil {
			return residueErr
		}
		if residue {
			return fmt.Errorf("%w: unregistered session files remain", desktopbridge.ErrSessionConflict)
		}
		controller.SetFreshSessionPath(path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load desktop bridge session: %w", err)
	}
	controller.Resume(loaded, path)
	return nil
}

// hasBridgeSessionResidue detects durable sidecars left behind after a
// transcript is removed. They prevent an unknown ID from being reused fresh.
func hasBridgeSessionResidue(transcriptPath string) (bool, error) {
	guardianPath := guardian.PathFor(transcriptPath)
	residuePaths := []string{transcriptPath, sessionstore.SessionInboxDir(transcriptPath),
		sessionstore.SessionCheckpointDir(transcriptPath), sessionstore.SessionJobsDir(transcriptPath),
		sessionstore.SessionCleanupPending(transcriptPath), guardianPath, guardian.CursorPathFor(transcriptPath)}
	residuePaths = append(residuePaths, sessionstore.SessionSidecarFiles(transcriptPath)...)
	residuePaths = append(residuePaths, sessionstore.SessionSidecarFiles(guardianPath)...)
	for _, residuePath := range residuePaths {
		if residuePath == "" {
			continue
		}
		_, err := os.Lstat(residuePath)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("inspect desktop bridge session residue: %w", err)
		}
	}
	// Parent-owned subagent transcripts live in a shared directory rather than
	// beside the parent transcript, but removal treats them as part of the same
	// durable session. Do not recycle the parent ID while any remain.
	subagents, err := agent.ListSubagentsByParent(filepath.Dir(transcriptPath), agent.BranchID(transcriptPath))
	if err != nil {
		return false, fmt.Errorf("inspect desktop bridge subagent residue: %w", err)
	}
	if len(subagents) != 0 {
		return true, nil
	}
	return false, nil
}

// bridgeSessionPath keeps the bridge on the shared session-path rule. The
// workspace is deliberately absent: it is UI metadata and never selects the
// transcript directory.
func bridgeSessionPath(sessionDir, sessionID string) (string, error) {
	if sessionpath.IsLegacyID(sessionID) {
		return registeredLegacySessionPath(sessionID)
	}
	return sessionpath.TranscriptPath(sessionDir, sessionID)
}

// controllerRuntime adapts the established controller to the bridge's minimal
// Runtime surface.
type controllerRuntime struct {
	modelTimings        *modelTimingBuffer
	historyCache        bridgeHistoryCache
	liveCompactRatio    *liveCompactionSettings
	effort              string
	controller          *control.Controller
	sessionID           string
	lifecycleSink       *bridgeLifecycleSink
	runningWorkStop     func()
	snapshotStop        chan struct{}
	snapshotStopped     chan struct{}
	snapshotStopOne     sync.Once
	snapshotPending     atomic.Bool
	snapshotRetryAt     atomic.Int64
	snapshotActivity    func() error
	deleting            atomic.Bool
	deleted             atomic.Bool
	removeArtifacts     func(string) error
	oauthMu             sync.Mutex
	oauthFlows          map[string]*mcpOAuthFlow
	terminalMu          sync.Mutex
	terminals           terminalManager
	terminalsClosed     bool
	terminalCreating    int
	terminalEvents      *desktopbridge.EventStream
	startTerminal       desktopterminal.ProcessStarter
	newTerminalManager  terminalManagerFactory
	replacementMu       sync.Mutex
	replacementRollback func() error
}

type mcpOAuthFlow struct {
	view   desktopbridge.MCPAuthFlow
	cancel context.CancelFunc
}

var desktopOpenMCPAuthURL = openMCPAuthURL
var desktopAuthorizeMCP = plugin.AuthorizeHTTPMCP

func previewGlobalWorkspace() (string, error) {
	home := appconfig.ReasonixHomeDir()
	if strings.TrimSpace(home) == "" {
		return "", desktopbridge.ErrInvalidWorkspacePath
	}
	root, err := filepath.Abs(filepath.Join(home, "global-workspace"))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", desktopbridge.ErrInvalidWorkspacePath
	}
	return filepath.EvalSymlinks(root)
}

func (r *controllerRuntime) LocalWorkspace() (string, error) {
	_, root, _, err := r.resolveWorkspacePath("")
	if err != nil {
		return "", err
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", desktopbridge.ErrInvalidWorkspacePath
	}
	return root, nil
}

func (r *controllerRuntime) SessionPath() string { return r.controller.SessionPath() }
func (r *controllerRuntime) ModelRef() string    { return r.controller.ModelRef() }
func (r *controllerRuntime) BoundShell() string  { return r.controller.BoundShell().Kind.String() }

// ModelSettingsState reports the fingerprint this controller was built with
// against the one saved on disk, which is how Submit learns a provider's API
// key changed after the controller froze its credentials.
func (r *controllerRuntime) ModelSettingsState() (string, string, error) {
	return r.controller.ModelSettingsState()
}

func (r *controllerRuntime) SessionBalance(ctx context.Context) (*desktopbridge.SessionBalance, error) {
	balance, err := r.controller.Balance(ctx)
	if err != nil || balance == nil {
		return nil, err
	}
	return &desktopbridge.SessionBalance{Available: balance.Available, Display: balance.Display()}, nil
}

func (r *controllerRuntime) MemoryRecall() desktopbridge.MemoryRecallView {
	trace := r.controller.LastMemoryRecall()
	view := desktopbridge.MemoryRecallView{
		Query: trace.Query, Hits: []desktopbridge.MemoryRecallHit{}, Omitted: trace.Omitted,
		CharBudget: trace.CharBudget, UsedChars: trace.UsedChars, Suppressed: trace.Suppressed,
	}
	for _, hit := range trace.Hits {
		view.Hits = append(view.Hits, desktopbridge.MemoryRecallHit{
			ID: hit.Memory.ID, Revision: hit.Memory.Revision, Name: hit.Memory.Name,
			Title: hit.Memory.Title, Type: string(hit.Memory.Type), Scope: string(hit.Memory.Scope),
			Score: hit.Score, Freshness: hit.Freshness, Reason: hit.Reason, Snippet: hit.Snippet,
		})
	}
	return view
}

func (r *controllerRuntime) SetReasoningLanguage(language string) {
	r.controller.SetReasoningLanguage(language)
}

// MCPRuntimeStatus projects only current Host diagnostics. Reading this never
// starts an MCP server or exposes raw startup errors, tool schemas, or secrets.
func (r *controllerRuntime) MCPRuntimeStatus() []desktopbridge.MCPRuntimeServer {
	host := r.controller.Host()
	if host == nil {
		return nil
	}
	const maxServers = 100
	const maxTools = 100
	out := make([]desktopbridge.MCPRuntimeServer, 0)
	seen := map[string]bool{}
	for _, server := range host.Servers() {
		if len(out) >= maxServers {
			break
		}
		name := strings.TrimSpace(server.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		view := desktopbridge.MCPRuntimeServer{
			Name: name, Status: "connected", ToolCount: server.Tools,
			ProtocolVersion: server.ProtocolVersion, SessionState: string(server.SessionState),
			ReconnectAttempts: server.ReconnectAttempts, ErrorKind: string(server.LastErrorKind),
		}
		for _, tool := range server.ToolList {
			if len(view.Tools) >= maxTools {
				break
			}
			view.Tools = append(view.Tools, desktopbridge.MCPRuntimeTool{
				Name:        truncateMCPStatusText(tool.Name, 120),
				Description: truncateMCPStatusText(tool.Description, 300),
			})
		}
		out = append(out, view)
	}
	for _, failure := range host.Failures() {
		if len(out) >= maxServers {
			break
		}
		name := strings.TrimSpace(failure.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, desktopbridge.MCPRuntimeServer{Name: name, Status: "failed", ErrorKind: truncateMCPStatusText(failure.Stage, 80)})
	}
	for _, name := range host.ConnectingServers() {
		if len(out) >= maxServers {
			break
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, desktopbridge.MCPRuntimeServer{Name: name, Status: "initializing"})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// MCPRuntimeAction controls one MCP connection for this controller only. The
// durable activation preference is checked for connects and is never changed
// by this session-level action.
func (r *controllerRuntime) MCPRuntimeAction(name, action string) (int, error) {
	if r == nil || r.controller == nil {
		return 0, errors.New("MCP runtime is unavailable")
	}
	if r.State() != "idle" {
		return 0, errors.New("MCP connection changes require an idle session")
	}
	name = strings.TrimSpace(name)
	cfg, err := appconfig.LoadForRootReadOnly(r.controller.WorkspaceRoot())
	if err != nil {
		return 0, err
	}
	var entry *appconfig.PluginEntry
	for i := range cfg.Plugins {
		if cfg.Plugins[i].Name == name {
			entry = &cfg.Plugins[i]
			break
		}
	}
	if entry == nil {
		return 0, fmt.Errorf("no configured MCP server named %q", name)
	}
	switch action {
	case "connect":
		enabled, err := appconfig.DefaultMCPActivationStore().IsEnabled(*entry, r.controller.WorkspaceRoot())
		if err != nil {
			return 0, err
		}
		if !enabled {
			return 0, fmt.Errorf("MCP server %q is disabled in settings", name)
		}
		r.controller.DisconnectMCPServer(name)
		count, err := r.controller.ConnectConfiguredMCPServer(name)
		if err != nil {
			return 0, err
		}
		if host := r.controller.Host(); host != nil {
			host.ClearFailure(name)
		}
		return count, nil
	case "disconnect":
		r.controller.DisconnectMCPServer(name)
		return 0, nil
	default:
		return 0, desktopbridge.ErrInvalidInput
	}
}

func (r *controllerRuntime) ClearMCPAuthentication(name string) (bool, error) {
	if r == nil || r.controller == nil {
		return false, errors.New("MCP runtime is unavailable")
	}
	if r.State() != "idle" {
		return false, errors.New("clearing MCP credentials requires an idle session")
	}
	name = strings.TrimSpace(name)
	root := r.controller.WorkspaceRoot()
	cfg, err := appconfig.LoadForRootReadOnly(root)
	if err != nil {
		return false, err
	}
	var entry *appconfig.PluginEntry
	for i := range cfg.Plugins {
		if cfg.Plugins[i].Name == name {
			entry = &cfg.Plugins[i]
			break
		}
	}
	if entry == nil {
		return false, fmt.Errorf("no configured MCP server named %q", name)
	}
	if entry.Source == appconfig.MCPSourcePluginPackage {
		return false, errors.New("MCP server credentials are managed by an installed plugin package")
	}
	specs := boot.PluginSpecsForRootWithOptions([]appconfig.PluginEntry{*entry}, root, boot.PluginSpecOptions{
		DefaultCallTimeout: 30 * time.Second,
		ConfigSource:       string(entry.Source), StateHome: appconfig.ReasonixHomeDir(),
		Network: cfg.Sandbox.Network,
	})
	if len(specs) != 1 {
		return false, errors.New("MCP authentication state could not be located")
	}
	oauthChanged, err := plugin.ClearHTTPMCPOAuth(specs[0])
	if err != nil {
		return false, err
	}
	_, configChanged, _, err := appconfig.ClearPluginAuthenticationInSourceForRoot(root, name)
	if err != nil {
		return false, err
	}
	r.controller.DisconnectMCPServer(name)
	if host := r.controller.Host(); host != nil {
		host.ClearFailure(name)
	}
	r.markSnapshotPending()
	return oauthChanged || configChanged, nil
}

func (r *controllerRuntime) StartMCPOAuth(name string) (string, error) {
	if r == nil || r.controller == nil {
		return "", errors.New("MCP runtime is unavailable")
	}
	if r.State() != "idle" {
		return "", errors.New("MCP authorization requires an idle session")
	}
	name = strings.TrimSpace(name)
	root := r.controller.WorkspaceRoot()
	cfg, err := appconfig.LoadForRootReadOnly(root)
	if err != nil {
		return "", err
	}
	var entry *appconfig.PluginEntry
	for i := range cfg.Plugins {
		if cfg.Plugins[i].Name == name {
			entry = &cfg.Plugins[i]
			break
		}
	}
	if entry == nil || !mcpdiag.CanUseHTTPMCPOAuth(entry.Type, entry.URL, mcpdiag.HasAuthConfig(entry.Headers, entry.Env, entry.URL)) {
		return "", errors.New("MCP server is not eligible for browser authorization")
	}
	flowID, err := newMCPAuthFlowID()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	flow := &mcpOAuthFlow{view: desktopbridge.MCPAuthFlow{ID: flowID, Name: name, Status: "pending"}, cancel: cancel}
	r.oauthMu.Lock()
	if r.oauthFlows == nil {
		r.oauthFlows = map[string]*mcpOAuthFlow{}
	}
	for id, current := range r.oauthFlows {
		if current.view.Status != "pending" {
			delete(r.oauthFlows, id)
		}
	}
	if len(r.oauthFlows) >= 4 {
		r.oauthMu.Unlock()
		cancel()
		return "", errors.New("too many MCP authorization flows are active")
	}
	r.oauthFlows[flowID] = flow
	r.oauthMu.Unlock()
	go func() {
		err := r.authorizeMCP(ctx, root, *entry)
		cancel()
		r.oauthMu.Lock()
		defer r.oauthMu.Unlock()
		current := r.oauthFlows[flowID]
		if current == nil || current.view.Status != "pending" {
			return
		}
		if err == nil {
			current.view.Status = "complete"
		} else if errors.Is(ctx.Err(), context.Canceled) {
			current.view.Status = "canceled"
		} else {
			current.view.Status = "failed"
		}
	}()
	return flowID, nil
}

func (r *controllerRuntime) authorizeMCP(ctx context.Context, root string, entry appconfig.PluginEntry) error {
	cfg, err := appconfig.LoadForRootReadOnly(root)
	if err != nil {
		return err
	}
	httpClient, err := netclient.NewHTTPClient(cfg.NetworkProxySpec(), netclient.TransportOptions{})
	if err != nil {
		return err
	}
	specs := boot.PluginSpecsForRootWithOptions([]appconfig.PluginEntry{entry}, root, boot.PluginSpecOptions{
		DefaultCallTimeout: time.Duration(cfg.MCPCallTimeoutSeconds()) * time.Second,
		LaunchManager:      mcplaunch.ForWorkspace(appconfig.ReasonixHomeDir(), root),
		ConfigSource:       string(entry.Source), StateHome: appconfig.ReasonixHomeDir(),
		WriterRoots: cfg.WriteRootsForRoot(root), ForbidReadRoots: boot.RuntimeForbidReadRoots(cfg, root),
		Network: cfg.Sandbox.Network, OAuthHTTPClient: httpClient,
	})
	if len(specs) != 1 {
		return errors.New("MCP authorization settings could not be loaded")
	}
	return desktopAuthorizeMCP(ctx, specs[0], desktopOpenMCPAuthURL)
}

func (r *controllerRuntime) MCPOAuthStatus(flowID string) (desktopbridge.MCPAuthFlow, error) {
	r.oauthMu.Lock()
	defer r.oauthMu.Unlock()
	flow := r.oauthFlows[flowID]
	if flow == nil {
		return desktopbridge.MCPAuthFlow{}, desktopbridge.ErrSessionNotFound
	}
	return flow.view, nil
}

func (r *controllerRuntime) CancelMCPOAuth(flowID string) error {
	r.oauthMu.Lock()
	defer r.oauthMu.Unlock()
	flow := r.oauthFlows[flowID]
	if flow == nil {
		return desktopbridge.ErrSessionNotFound
	}
	if flow.view.Status != "pending" {
		return errors.New("MCP authorization flow is already finished")
	}
	flow.view.Status = "canceled"
	flow.cancel()
	return nil
}

func (r *controllerRuntime) cancelMCPOAuthFlows() {
	r.oauthMu.Lock()
	defer r.oauthMu.Unlock()
	for _, flow := range r.oauthFlows {
		if flow.view.Status == "pending" {
			flow.view.Status = "canceled"
			flow.cancel()
		}
	}
}

func newMCPAuthFlowID() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", raw[:]), nil
}

func openMCPAuthURL(rawURL string) error {
	var command string
	var args []string
	switch goRuntime.GOOS {
	case "darwin":
		command, args = "open", []string{rawURL}
	case "windows":
		command, args = "rundll32", []string{"url.dll,FileProtocolHandler", rawURL}
	default:
		command, args = "xdg-open", []string{rawURL}
	}
	cmd := exec.Command(command, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("unable to open the system browser: %w", err)
	}
	_ = cmd.Process.Release()
	return nil
}

func truncateMCPStatusText(value string, limit int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return string(runes)
}

func (r *controllerRuntime) Title() string {
	meta, ok, err := agent.LoadBranchMeta(r.SessionPath())
	if err != nil || !ok {
		return ""
	}
	return meta.CustomTitle
}

func (r *controllerRuntime) Rename(title string) error {
	// LoadBranchMeta sanitizes transient message wrappers even in CustomTitle.
	// A title changed by that read path cannot be a stable SQLite/sidecar
	// mirror, so reject it before persisting a durable rename intent.
	if agent.UserPreviewText(title) != title {
		return desktopbridge.ErrInvalidTitle
	}
	if r.sessionID == "" || appconfig.DesktopSessionIdentityPath() == "" {
		return agent.RenameSession(r.SessionPath(), title)
	}
	identities, err := sessionidentity.Open(context.Background(), appconfig.DesktopSessionIdentityPath(), appconfig.SessionProfileRoot())
	if err != nil {
		return fmt.Errorf("open session identity for title update: %w", err)
	}
	defer func() { _ = identities.Close() }()
	record, exists, err := identities.Get(context.Background(), r.sessionID)
	if err != nil {
		return fmt.Errorf("read session identity for title update: %w", err)
	}
	if !exists {
		return fmt.Errorf("session identity for title update: %w", sessionidentity.ErrSessionNotFound)
	}
	path := r.SessionPath()
	if filepath.Clean(record.Path) != filepath.Clean(path) {
		return fmt.Errorf("session identity for title update: %w", sessionidentity.ErrPathChanged)
	}
	if info, statErr := os.Lstat(sessionstore.SessionMeta(path)); statErr == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: session title metadata is not a regular file", desktopbridge.ErrSessionConflict)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("inspect session metadata for title update: %w", statErr)
	}
	meta, _, err := agent.LoadBranchMeta(path)
	if err != nil {
		return fmt.Errorf("read session metadata for title update: %w", err)
	}
	if err := identities.BeginManualTitleRename(context.Background(), r.sessionID, path, meta.CustomTitle, title, record.TitleRevision); err != nil {
		return fmt.Errorf("begin session identity title update: %w", err)
	}
	if err := agent.RenameSessionIfTitleUnchanged(path, meta.CustomTitle, title); err != nil {
		if latest, exists, readErr := agent.LoadBranchMeta(path); readErr == nil &&
			(!exists && meta.CustomTitle == "" || exists && latest.CustomTitle == meta.CustomTitle) {
			_ = identities.AbandonManualTitleRename(context.Background(), r.sessionID, record.TitleRevision)
		}
		if errors.Is(err, agent.ErrSessionTitleChanged) {
			return fmt.Errorf("%w: session title metadata changed during rename", desktopbridge.ErrSessionConflict)
		}
		return err
	}
	if err := identities.CommitManualTitleRename(context.Background(), r.sessionID, path); err != nil {
		// A failed SQLite statement does not prove whether a commit happened.
		// Restore the previous sidecar title only after a fresh read proves the
		// identity row did not change. An unfinished durable intent remains if
		// restoration or intent cleanup fails, so a later open can retry safely.
		current, stillExists, readErr := identities.Get(context.Background(), r.sessionID)
		if readErr == nil && stillExists && current.Path == record.Path && current.State == record.State &&
			current.Title == record.Title && current.TitleSource == record.TitleSource && current.TitleRevision == record.TitleRevision {
			if restoreErr := agent.RenameSessionIfTitleUnchanged(path, title, meta.CustomTitle); restoreErr != nil {
				return fmt.Errorf("update session identity title: %w; sidecar compensation failed", err)
			}
			if abandonErr := identities.AbandonManualTitleRename(context.Background(), r.sessionID, record.TitleRevision); abandonErr != nil {
				return fmt.Errorf("update session identity title: %w; title intent cleanup failed", err)
			}
		}
		return fmt.Errorf("update session identity title: %w", err)
	}
	return nil
}

// Delete sweeps the session's durable artifacts through the controller's own
// removal path, so the bridge cannot drift from what the core considers a
// session to be, then releases the controller without a shutdown snapshot.
func (r *controllerRuntime) Delete() error {
	if r.deleted.Load() {
		return nil
	}
	path := r.SessionPath()
	remove := r.removeArtifacts
	if remove == nil {
		remove = control.RemoveSessionArtifacts
	}
	identityPath := appconfig.DesktopSessionIdentityPath()
	managed := r.sessionID != "" && identityPath != "" && appconfig.SessionDir() != "" &&
		pathidentity.Canonical(appconfig.SessionDir()) == pathidentity.Canonical(r.controller.SessionDir())
	if !managed {
		if err := remove(path); err != nil {
			return err
		}
		terminalErr := r.closeTerminals()
		r.closeController()
		r.deleted.Store(true)
		return terminalErr
	}
	identities, err := sessionidentity.Open(context.Background(), identityPath, filepath.Dir(r.controller.SessionDir()))
	if err != nil {
		return fmt.Errorf("open session identity for deletion: %w", err)
	}
	defer identities.Close()
	if err := identities.BeginDelete(context.Background(), r.sessionID, path); err != nil {
		return fmt.Errorf("fence desktop bridge session deletion: %w", bridgeIdentityConflict(err))
	}
	r.deleting.Store(true)
	if err := r.closeTerminals(); err != nil {
		return err
	}
	if err := remove(path); err != nil {
		return err
	}
	if err := identities.FinishDelete(context.Background(), r.sessionID, path); err != nil {
		return fmt.Errorf("finalize desktop bridge session deletion: %w", bridgeIdentityConflict(err))
	}
	r.closeController()
	r.deleted.Store(true)
	return nil
}

func (r *controllerRuntime) State() string {
	if r.deleted.Load() {
		return "deleted"
	}
	if r.deleting.Load() {
		return "deleting"
	}
	status := r.controller.RuntimeStatus()
	status = r.snapshotIfSettled(status)
	switch {
	case status.PendingPrompt:
		return "paused"
	case status.Running:
		return "running"
	default:
		return "idle"
	}
}

// Idle display state does not imply that the runtime's background resources
// can be closed. Navigation eviction must retain jobs, PTYs and OAuth flows.
func (r *controllerRuntime) KeepRuntimeResident() bool {
	if r.controller.RuntimeStatus().BackgroundJobs != 0 {
		return true
	}
	r.terminalMu.Lock()
	retained := r.terminalCreating != 0
	if r.terminals != nil {
		view, err := r.terminals.Workspace()
		retained = retained || err != nil || len(view.Sessions) != 0
	}
	r.terminalMu.Unlock()
	if retained {
		return true
	}
	r.oauthMu.Lock()
	defer r.oauthMu.Unlock()
	for _, flow := range r.oauthFlows {
		if flow.view.Status == "pending" {
			return true
		}
	}
	return false
}

const bridgeHistoryMaxContentRunes = 16_000

func bridgeHistoryMessageVisible(message provider.Message) bool {
	return message.Role == provider.RoleUser && message.Origin != provider.MessageOriginHost && !sessioncontext.IsContent(message.Content) && !agent.IsPinnedContextRevision(message) ||
		message.Role == provider.RoleAssistant
}

func bridgeHistoryMessageContent(message provider.Message) string {
	if message.Role == provider.RoleUser {
		return agent.UserMessageText(message)
	}
	return message.Content
}

func projectBridgeHistory(history []provider.Message) []desktopbridge.HistoryMessage {
	messages := make([]desktopbridge.HistoryMessage, 0, len(history))
	tokens, _ := agent.ConversationPrefixTokens(history)
	usage := newHistoryUsage()
	for index, message := range history {
		if failure, ok := bridgeNoDeliverableHistory(message); ok {
			messages = append(messages, failure)
			continue
		}
		if message.Role == provider.RoleUser && bridgeHistoryMessageVisible(message) {
			usage = newHistoryUsage()
		}
		if message.Role == provider.RoleAssistant {
			usage.add(message.RequestUsage)
		}
		// Session-context is provider-facing runtime metadata, not a user
		// question. It is persisted as a host-authored user-role message so the
		// model can see it, but must never be projected into the chat transcript.
		if !bridgeHistoryMessageVisible(message) {
			continue
		}
		var role string
		switch message.Role {
		case provider.RoleUser:
			role = "user"
		case provider.RoleAssistant:
			role = "assistant"
		default:
			continue
		}
		content := bridgeHistoryMessageContent(message)
		if strings.TrimSpace(content) == "" {
			continue
		}
		content, truncated := truncateBridgeHistoryContent(content)
		forkToken := ""
		if role == "assistant" && len(message.ToolCalls) == 0 && len(tokens) == len(history) {
			forkToken = tokens[index]
		}
		messages = append(messages, desktopbridge.HistoryMessage{
			Role:           role,
			Content:        content,
			Truncated:      truncated,
			WorkDurationMs: message.WorkDurationMs,
			CreatedAtMs:    message.CreatedAt,
			TurnUsage:      usage.snapshot(role == "assistant"),
			ForkToken:      forkToken,
		})
	}
	return messages
}

func (r *controllerRuntime) AttachFile(path string) (desktopbridge.AttachmentView, error) {
	if !filepath.IsAbs(path) {
		return desktopbridge.AttachmentView{}, desktopbridge.ErrInvalidAttachment
	}
	name := filepath.Base(path)
	ext := strings.ToLower(filepath.Ext(path))
	isImage := ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".gif" || ext == ".webp"
	var (
		rel string
		err error
	)
	if isImage {
		rel, err = control.SaveImageFileInRoot(r.controller.WorkspaceRoot(), path)
	} else {
		rel, err = control.SaveAttachmentFileInRoot(r.controller.WorkspaceRoot(), path)
	}
	if err != nil {
		return desktopbridge.AttachmentView{}, fmt.Errorf("%w: copy selected file", desktopbridge.ErrInvalidAttachment)
	}
	info, err := os.Stat(filepath.Join(r.controller.WorkspaceRoot(), filepath.FromSlash(rel)))
	if err != nil {
		return desktopbridge.AttachmentView{}, fmt.Errorf("read copied attachment metadata: %w", err)
	}
	return desktopbridge.AttachmentView{Path: rel, Name: name, Size: info.Size(), IsImage: isImage}, nil
}

const bridgeWorkspaceEntryLimit = 200

const bridgeWorkspacePreviewLimit = 512 << 10

// resolveWorkspacePath validates a renderer-supplied relative path and
// resolves symlinks before any filesystem access. Returning the normalized
// relative spelling separately keeps responses stable even when a path points
// through a symlink that remains inside the workspace.
func (r *controllerRuntime) resolveWorkspacePath(rel string) (string, string, string, error) {
	root := r.controller.WorkspaceRoot()
	if strings.TrimSpace(root) == "" {
		root = "."
	}
	base, err := filepath.Abs(root)
	if err != nil {
		return "", "", "", err
	}
	rawRel := strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if strings.HasPrefix(rawRel, "/") || filepath.VolumeName(rawRel) != "" {
		return "", "", "", fmt.Errorf("%w: absolute paths are not allowed", desktopbridge.ErrInvalidWorkspacePath)
	}
	cleanRel := strings.Trim(rawRel, "/")
	if len(cleanRel) > 1024 || strings.ContainsRune(cleanRel, '\x00') {
		return "", "", "", desktopbridge.ErrInvalidWorkspacePath
	}
	if cleanRel == "." {
		cleanRel = ""
	}
	candidate := base
	if cleanRel != "" {
		candidate = filepath.Join(base, filepath.FromSlash(cleanRel))
		relative, relErr := filepath.Rel(base, candidate)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			return "", "", "", fmt.Errorf("%w: path escapes root", desktopbridge.ErrInvalidWorkspacePath)
		}
	}
	resolvedBase, resolveErr := filepath.EvalSymlinks(base)
	if resolveErr != nil {
		return "", "", "", resolveErr
	}
	resolvedPath, resolveErr := filepath.EvalSymlinks(candidate)
	if resolveErr != nil {
		return "", "", "", resolveErr
	}
	resolvedRelative, resolveErr := filepath.Rel(resolvedBase, resolvedPath)
	if resolveErr != nil || resolvedRelative == ".." || strings.HasPrefix(resolvedRelative, ".."+string(os.PathSeparator)) {
		return "", "", "", fmt.Errorf("%w: symlink escapes root", desktopbridge.ErrInvalidWorkspacePath)
	}
	return base, resolvedPath, cleanRel, nil
}

// ListWorkspace exposes the same bounded, one-level view used by the stable
// desktop file-reference picker. Paths are always relative to the active
// workspace and generated/vendor directories stay hidden.
func (r *controllerRuntime) ListWorkspace(rel string) (desktopbridge.WorkspaceList, error) {
	_, dir, cleanRel, err := r.resolveWorkspacePath(rel)
	if err != nil {
		return desktopbridge.WorkspaceList{}, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return desktopbridge.WorkspaceList{}, err
	}
	result := make([]desktopbridge.WorkspaceEntry, 0, minInt(len(entries), bridgeWorkspaceEntryLimit))
	for _, entry := range entries {
		name := entry.Name()
		isDir := entry.IsDir()
		entryPath := name
		if cleanRel != "" {
			entryPath = cleanRel + "/" + name
		}
		if fileref.SkipEntry(entryPath, name, isDir) {
			continue
		}
		if !isDir {
			info, infoErr := entry.Info()
			if infoErr != nil || !info.Mode().IsRegular() {
				continue
			}
		}
		result = append(result, desktopbridge.WorkspaceEntry{Name: name, Path: filepath.ToSlash(entryPath), IsDir: isDir})
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].IsDir != result[j].IsDir {
			return result[i].IsDir
		}
		left, right := strings.ToLower(result[i].Name), strings.ToLower(result[j].Name)
		if left == right {
			return result[i].Name < result[j].Name
		}
		return left < right
	})
	truncated := len(result) > bridgeWorkspaceEntryLimit
	if truncated {
		result = result[:bridgeWorkspaceEntryLimit]
	}
	return desktopbridge.WorkspaceList{Path: cleanRel, Entries: result, Truncated: truncated}, nil
}

// ReadWorkspaceFile returns at most bridgeWorkspacePreviewLimit bytes of a
// regular text file. Binary and invalid-UTF-8 files are identified without
// returning their contents to the renderer.
func (r *controllerRuntime) ReadWorkspaceFile(rel string) (desktopbridge.WorkspaceFilePreview, error) {
	_, resolvedPath, cleanRel, err := r.resolveWorkspacePath(rel)
	// Chat replies sometimes cite only a filename. Prefer the exact root path;
	// search only a missing bare name, never repair an explicit directory path.
	if errors.Is(err, os.ErrNotExist) && isBareWorkspaceFilename(rel) {
		var matched string
		matched, err = findWorkspaceFilename(r.controller.WorkspaceRoot(), strings.TrimSpace(rel))
		if err == nil {
			_, resolvedPath, cleanRel, err = r.resolveWorkspacePath(matched)
		}
	}
	if err != nil {
		return desktopbridge.WorkspaceFilePreview{}, workspaceFileAccessError(err)
	}
	if cleanRel == "" {
		return desktopbridge.WorkspaceFilePreview{}, fmt.Errorf("%w: a file path is required", desktopbridge.ErrInvalidWorkspacePath)
	}
	info, err := os.Stat(resolvedPath)
	if err != nil {
		return desktopbridge.WorkspaceFilePreview{}, workspaceFileAccessError(err)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return desktopbridge.WorkspaceFilePreview{}, fmt.Errorf("%w: path is not a regular file", desktopbridge.ErrInvalidWorkspacePath)
	}
	file, err := os.Open(resolvedPath)
	if err != nil {
		return desktopbridge.WorkspaceFilePreview{}, workspaceFileAccessError(err)
	}
	defer file.Close()
	buffer := make([]byte, bridgeWorkspacePreviewLimit+1)
	read, readErr := io.ReadFull(file, buffer)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return desktopbridge.WorkspaceFilePreview{}, fmt.Errorf("read workspace file: %w", readErr)
	}
	truncated := read > bridgeWorkspacePreviewLimit
	if truncated {
		buffer = buffer[:bridgeWorkspacePreviewLimit]
	} else {
		buffer = buffer[:read]
	}
	preview := desktopbridge.WorkspaceFilePreview{Path: filepath.ToSlash(cleanRel), Size: info.Size(), Truncated: truncated}
	if bytes.IndexByte(buffer, 0) != -1 || !utf8.Valid(buffer) {
		preview.Binary = true
		return preview, nil
	}
	preview.Body = string(buffer)
	return preview, nil
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func truncateBridgeHistoryContent(content string) (string, bool) {
	runes := []rune(content)
	if len(runes) <= bridgeHistoryMaxContentRunes {
		return content, false
	}
	return string(runes[:bridgeHistoryMaxContentRunes]) + "\n\n[Preview truncated this message]", true
}

func (r *controllerRuntime) TrySteer(input string) bool {
	return r.controller.TrySteer(input)
}

func (r *controllerRuntime) ContinueTurn() bool {
	accepted := r.controller.ContinueTurn()
	if accepted {
		r.markSnapshotPending()
	}
	return accepted
}

func (r *controllerRuntime) Submit(input string) {
	trackTurn := shouldSnapshotSubmission(r.controller, input)
	r.controller.SubmitHTTP(input)
	if trackTurn {
		r.markSnapshotPending()
	}
}

func shouldSnapshotSubmission(controller *control.Controller, input string) bool {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return false
	}
	return controller.ClassifySubmitRoute(input) == control.SubmitTurnStarted
}

func (r *controllerRuntime) markSnapshotPending() {
	if r != nil {
		r.snapshotPending.Store(true)
		r.snapshotRetryAt.Store(0)
	}
}

func (r *controllerRuntime) snapshotIfSettled(status control.RuntimeStatus) control.RuntimeStatus {
	if status.Running || status.PendingPrompt || !r.snapshotPending.Load() {
		return status
	}
	if retryAt := r.snapshotRetryAt.Load(); retryAt > time.Now().UnixNano() {
		return status
	}
	if !r.snapshotPending.Swap(false) {
		return status
	}
	// A submit/approval may start after the first status read. If so, restore
	// the pending marker for the next settled observation instead of snapshotting
	// an in-flight transcript and consuming the completion checkpoint.
	status = r.controller.RuntimeStatus()
	if status.Running || status.PendingPrompt {
		r.snapshotPending.Store(true)
		return status
	}
	snapshot := r.snapshotActivity
	if snapshot == nil {
		snapshot = r.controller.SnapshotActivity
	}
	if err := snapshot(); err != nil {
		r.snapshotPending.Store(true)
		r.snapshotRetryAt.Store(time.Now().Add(time.Second).UnixNano())
		slog.Warn("desktop bridge: snapshot completed turn", "session_id", r.sessionID, "err", err)
		return status
	}
	if err := persistBridgeApprovalMode(r.controller); err != nil {
		r.snapshotPending.Store(true)
		r.snapshotRetryAt.Store(time.Now().Add(time.Second).UnixNano())
		slog.Warn("desktop bridge: persist session approval mode", "session_id", r.sessionID, "err", err)
		return status
	}
	r.snapshotRetryAt.Store(0)
	return status
}

func validBridgeApprovalMode(mode string) bool {
	return mode == control.ToolApprovalAsk || mode == control.ToolApprovalAuto || mode == control.ToolApprovalYolo
}

func persistBridgeApprovalMode(controller *control.Controller) error {
	path := controller.SessionPath()
	if path == "" {
		return nil
	}
	mode := controller.ToolApprovalMode()
	if !validBridgeApprovalMode(mode) {
		return nil
	}
	meta, exists, err := agent.LoadBranchMeta(path)
	if err != nil {
		return err
	}
	if exists && meta.ToolApprovalMode == mode {
		return nil
	}
	return agent.UpdateBranchMeta(path, false, func(current *agent.BranchMeta) error {
		current.ToolApprovalMode = mode
		return nil
	})
}

func (r *controllerRuntime) startTurnSnapshotMonitor() {
	r.snapshotStop = make(chan struct{})
	r.snapshotStopped = make(chan struct{})
	go func() {
		defer close(r.snapshotStopped)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.snapshotStop:
				return
			case <-ticker.C:
				status := r.controller.RuntimeStatus()
				_ = r.snapshotIfSettled(status)
			}
		}
	}()
}

func (r *controllerRuntime) stopTurnSnapshotMonitor() {
	if r == nil || r.snapshotStop == nil {
		return
	}
	r.snapshotStopOne.Do(func() { close(r.snapshotStop) })
	<-r.snapshotStopped
}

func (r *controllerRuntime) Cancel() {
	r.controller.Cancel()
	r.markSnapshotPending()
}

func (r *controllerRuntime) Approve(promptID string, allow bool) {
	r.controller.Approve(promptID, allow, false, false)
	r.markSnapshotPending()
}

func (r *controllerRuntime) AnswerQuestion(promptID string, answers []desktopbridge.AskAnswer) error {
	selected := make([]event.AskAnswer, len(answers))
	for i, answer := range answers {
		selected[i] = event.AskAnswer{QuestionID: answer.QuestionID, Selected: append([]string(nil), answer.Selected...)}
	}
	err := r.controller.AnswerQuestionChecked(promptID, selected)
	if err == nil {
		r.markSnapshotPending()
	}
	return err
}

func (r *controllerRuntime) AnswerMCPInteraction(promptID, action string, content map[string]any) error {
	err := r.controller.AnswerMCPInteractionChecked(promptID, action, content)
	if err == nil {
		r.markSnapshotPending()
	}
	return err
}

func (r *controllerRuntime) ReplayPendingPrompts() {
	r.controller.ReplayPendingPrompts()
	r.markSnapshotPending()
}

func (r *controllerRuntime) Shutdown() error {
	terminalErr := r.closeTerminals()
	r.cancelMCPOAuthFlows()
	r.stopTurnSnapshotMonitor()
	if r.deleting.Load() {
		// A failed or interrupted sweep has already fenced this identity.
		// Snapshotting here would recreate a transcript during deletion.
		r.closeController()
		return errors.Join(terminalErr, r.lifecycleSink.Close())
	}
	err := r.controller.SnapshotForShutdown()
	r.closeController()
	return errors.Join(terminalErr, err, r.lifecycleSink.Close())
}

func (r *controllerRuntime) ApprovalMode() string { return r.controller.ToolApprovalMode() }

func (r *controllerRuntime) SetApprovalMode(mode string) error {
	if !validBridgeApprovalMode(mode) {
		return fmt.Errorf("invalid approval mode")
	}
	if status := r.controller.RuntimeStatus(); status.Running || status.PendingPrompt {
		return desktopbridge.ErrSessionConflict
	}
	// Commit metadata before changing the live gate. A disk refusal leaves the
	// current posture intact; reopening uses the same durable branch preference.
	if err := agent.UpdateBranchMeta(r.controller.SessionPath(), false, func(meta *agent.BranchMeta) error {
		meta.ToolApprovalMode = mode
		return nil
	}); err != nil {
		return err
	}
	r.controller.SetToolApprovalMode(mode)
	return nil
}
