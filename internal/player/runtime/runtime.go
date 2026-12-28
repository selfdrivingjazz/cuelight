package runtime

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/player/screenshot"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

var errAppLaunch = errors.New("app launch failed")

type Reconciler struct {
	config Config
	deps   Dependencies

	snapshot        Snapshot
	etag            string
	epoch           string
	reportSeq       uint64
	watermark       uint64
	eventSeq        uint64
	events          []playerclient.NodeEvent
	conditions      map[string]playerclient.Condition
	lkg             renderer.Candidate
	activeRevoke    func()
	activeDelivery  string
	recovered       bool
	unknownPlayback bool
	screenshot      *screenshot.Executor

	// lkgAssignment is the assignment the LKG candidate was committed for;
	// placements is the composition placement feed bound to it.
	lkgAssignment        string
	signals              *signalFeed
	placements           *placementFeed
	placementMu          sync.Mutex
	placementPending     map[string]bool
	placementMedia       map[string]time.Time
	placementDiagnostics placementDiagnostics
	assets               assetBridge
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }
func (systemClock) Sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func New(config Config, dependencies Dependencies) (*Reconciler, error) {
	if dependencies.Controller == nil || dependencies.Journal == nil || dependencies.CAS == nil || dependencies.Capacity == nil || dependencies.Renderer == nil {
		return nil, errors.New("controller, journal, CAS, capacity, and renderer are required")
	}
	if config.Capabilities.Platform == "" || config.Capabilities.Architecture == "" || config.Capabilities.ProtocolVersion == "" || config.Capabilities.RendererVersion == "" || config.Capabilities.ProfileID == "" {
		return nil, errors.New("complete player capabilities are required")
	}
	if config.EventEpoch == "" || config.PublisherKeyID == "" || len(config.PublisherPublicKey) != 32 {
		return nil, errors.New("event epoch and publisher verification key are required")
	}
	if config.Probation <= 0 || config.ReconnectMinimum <= 0 || config.ReconnectMaximum < config.ReconnectMinimum || config.PartialGrace < 0 || config.StreamTTL <= config.Probation {
		return nil, errors.New("invalid runtime timing configuration")
	}
	localLimit := config.CacheMaxBytes
	if config.CacheMaxBytes == 0 {
		config.CacheMaxBytes = 8 << 30
	} else if config.CacheMaxBytes < 0 {
		return nil, errors.New("invalid player cache byte budget")
	}
	renewalLimit := config.StreamTTL / 2
	if config.PollWait >= renewalLimit || config.ReconnectMaximum >= renewalLimit {
		return nil, errors.New("poll and reconnect durations must be less than half the stream TTL")
	}
	if config.PollWait < 0 || config.MaxEvents < 1 || config.MaxEventBatch < 1 || config.MaxEventBatch > config.MaxEvents || config.MaxConditions < 1 || config.MaxMessageRunes < 1 {
		return nil, errors.New("invalid runtime output bounds")
	}
	if dependencies.Clock == nil {
		dependencies.Clock = systemClock{}
	}
	epoch, reportSequence, watermark, err := dependencies.Journal.EventProgress()
	if err != nil {
		return nil, fmt.Errorf("load runtime event progress: %w", err)
	}
	if epoch == "" {
		epoch = config.EventEpoch
		if err := dependencies.Journal.SetEventProgress(epoch, reportSequence, watermark); err != nil {
			return nil, fmt.Errorf("initialize runtime event progress: %w", err)
		}
	} else if epoch != config.EventEpoch {
		return nil, errors.New("configured event epoch differs from durable player epoch")
	}
	reconciler := &Reconciler{
		config: config, deps: dependencies, epoch: epoch, reportSeq: reportSequence,
		watermark: watermark, eventSeq: watermark, conditions: make(map[string]playerclient.Condition),
	}
	reconciler.assets.control.localLimit = localLimit
	if jobs, ok := dependencies.Controller.(screenshot.Jobs); ok && strings.TrimSpace(config.NodeID) != "" {
		if capturer, captureOK := dependencies.Renderer.(screenshot.Capturer); captureOK {
			reconciler.screenshot, _ = screenshot.New(screenshot.Config{NodeID: config.NodeID}, jobs, capturer)
		}
	}
	return reconciler, nil
}

func (r *Reconciler) Snapshot() Snapshot { return r.snapshot }

// Recover inspects the renderer before contacting the controller. A healthy
// renderer remains usable as LKG during an offline startup.
func (r *Reconciler) Recover(ctx context.Context) error {
	if r.recovered {
		return nil
	}
	status, err := r.deps.Renderer.Current(ctx)
	r.unknownPlayback = err != nil
	if err != nil {
		r.condition("RendererReady", false, "StartupInspectionFailed", err.Error())
		r.event("renderer_inspection_failed", 0, map[string]any{"reason": "current renderer unavailable"})
		return nil
	}
	r.recovered = true
	r.snapshot.CurrentContent = status.Current
	if status.Healthy && status.ReleaseDigest != "" && (status.Path != "" || status.Candidate.ReleaseDigest == status.ReleaseDigest) {
		r.lkg = status.Candidate
		if r.lkg.ReleaseDigest != status.ReleaseDigest {
			r.lkg = renderer.Candidate{ReleaseDigest: status.ReleaseDigest, Source: status.Path, Fit: "fit"}
		}
		r.snapshot.RenderingDigest = status.ReleaseDigest
		r.snapshot.HealthyDigest = status.ReleaseDigest
		r.snapshot.LastKnownGoodDigest = status.ReleaseDigest
		r.condition("RendererReady", true, "RecoveredHealthyPlayback", "")
	}
	if _, managed := r.deps.Controller.(cacheController); !managed {
		pins := make(map[string]bool)
		pinCandidate(pins, r.lkg)
		if _, err := r.prepareCache(ctx, pins, nil, 0); err != nil {
			r.event("cache_cleanup_failed", 0, map[string]any{"reason": err.Error()})
		}
	}
	return nil
}

func (r *Reconciler) Run(ctx context.Context) error {
	if err := r.Recover(ctx); err != nil {
		return err
	}
	defer r.stopPlacements()
	defer r.stopSignals()
	defer r.stopAssets()
	backoff := r.config.ReconnectMinimum
	capabilitiesSent := false
	var retry, awaitingPolicy, activeApp *playerclient.Assignment
	retryDelay := r.config.ReconnectMinimum
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.renewActive(ctx); err != nil {
			generation := r.snapshot.ObservedGeneration
			r.stopActive(ctx)
			if generation > 0 {
				_ = r.deps.Journal.RecordTransition(generation, StateSafe, "stop playback", "StreamCapabilityRenewalFailed")
			}
			r.condition("SafeMode", true, "StreamCapabilityRenewalFailed", "")
			r.event("safe_mode_entered", generation, nil)
		}
		if !capabilitiesSent {
			capabilities := r.config.Capabilities
			if _, ok := r.deps.Controller.(signalSource); ok && !slices.Contains(capabilities.Features, "signals-v1") {
				capabilities.Features = append(slices.Clip(capabilities.Features), "signals-v1")
			}
			if free, err := r.deps.Capacity.AvailableBytes(ctx); err == nil && free >= 0 {
				capabilities.FreeBytes = free
			}
			if err := r.deps.Controller.PutCapabilities(ctx, capabilities, stableKey(r.epoch, "capabilities", 0)); err != nil {
				r.controllerLost(err)
				if err := r.deps.Clock.Sleep(ctx, backoff); err != nil {
					return err
				}
				backoff = nextBackoff(backoff, r.config.ReconnectMaximum)
				continue
			}
			capabilitiesSent = true
			r.controllerRestored()
			backoff = r.config.ReconnectMinimum
			if r.deps.Hooks != nil {
				r.deps.Hooks.ControllerReachable(ctx)
			}
		}

		// Cache control is independent of assignment identity, including
		// on 304 responses and while no assignment is installed.
		if r.unknownPlayback {
			if err := r.Recover(ctx); err != nil {
				return err
			}
		}
		r.syncCache(ctx)
		if awaitingPolicy != nil && r.cachePolicy().MaxBytes > 0 {
			// Reuse the assignment only after control confirms the same
			// validator. A new generation or withdrawal always wins.
			retry, awaitingPolicy = awaitingPolicy, nil
		}
		wait := min(r.config.PollWait, 25*time.Second)
		if retry != nil {
			wait = 0 // The retry already waited. Check for supersession first.
		}
		result, err := r.deps.Controller.GetAssignment(ctx, r.etag, wait)
		// 404: control is reachable but has nothing for this node yet (never assigned, no
		// software target). It answers at once, so pace polls instead of flapping
		// controller_lost/controller_restored once per reconnect.
		var statusErr *playerclient.StatusError
		unassigned := errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
		if unassigned {
			// A closed software-only slot withdraws the assignment. Forget
			// its validator so reopening the same version yields 200, not 304.
			result, err = playerclient.AssignmentResult{}, nil
		}
		if err != nil {
			r.controllerLost(err)
			capabilitiesSent = false
			if err := r.deps.Clock.Sleep(ctx, backoff); err != nil {
				return err
			}
			backoff = nextBackoff(backoff, r.config.ReconnectMaximum)
			continue
		}
		r.controllerRestored()
		backoff = r.config.ReconnectMinimum
		if unassigned || result.ETag != "" {
			r.etag = result.ETag
		}
		if !unassigned {
			trusted := playerclient.ClockTrusted(r.deps.Clock.Now(), result.ServerTime)
			if trusted != r.config.Capabilities.ClockReliable {
				r.config.Capabilities.ClockReliable = trusted
				capabilitiesSent = false
			}
		}
		if !result.NotModified {
			activeApp, awaitingPolicy = nil, nil
			if result.Assignment.ReleaseID == "" {
				r.stopAssets()
				r.stopSignals()
			} else if result.Assignment.DesiredGeneration > int64(r.snapshot.DesiredGenerationSeen) {
				r.stopAssets()
			}
		}
		if r.deps.Hooks != nil {
			r.deps.Hooks.ControllerReachable(ctx)
			if !result.NotModified {
				r.deps.Hooks.AssignmentReceived(ctx, result.Assignment)
			}
		}
		replaying := retry != nil && result.NotModified
		if replaying {
			result.Assignment = *retry
			result.NotModified = false
		} else {
			retryDelay = r.config.ReconnectMinimum
		}
		retry = nil
		if !result.NotModified && result.Assignment.ReleaseID != "" {
			reconcileErr := r.Reconcile(ctx, result.Assignment)
			if reconcileErr != nil {
				var requestErr *playerclient.RequestError
				var statusErr *playerclient.StatusError
				transport := errors.As(reconcileErr, &requestErr)
				httpError := errors.As(reconcileErr, &statusErr)
				// A retry may lose the connection while fetching the release
				// or minting a token. Keep it through that intermediate 304.
				if errors.Is(reconcileErr, errCachePolicyPending) {
					awaitingPolicy = &result.Assignment
				} else if errors.Is(reconcileErr, errAppLaunch) || ((replaying || result.Assignment.PresentationKind == release.PresentationWeb) &&
					(transport || httpError && statusErr.StatusCode >= 500)) {
					retry = &result.Assignment
				}
				if transport || httpError {
					r.controllerLost(reconcileErr)
					capabilitiesSent = false
				}
			} else if r.lkg.AppAccess && r.lkgAssignment == result.Assignment.ID &&
				r.lkg.ReleaseDigest == result.Assignment.ReleaseDigest &&
				int64(r.snapshot.ObservedGeneration) == result.Assignment.DesiredGeneration {
				activeApp = &result.Assignment
			}
		} else if r.inspectActive(ctx) && activeApp != nil {
			// The committed app died. Retire its grant immediately and retry
			// through the normal assignment check, not a credential-less
			// rollback to the very same dead app.
			r.stopActive(ctx)
			r.lkg, r.lkgAssignment = renderer.Candidate{}, ""
			retry, activeApp = activeApp, nil
		}
		if r.deps.Hooks != nil {
			for _, external := range r.deps.Hooks.DrainEvents() {
				r.event(external.Type, 0, external.Data)
			}
		}
		for _, external := range r.placementDiagnostics.drain() {
			r.event(external.Type, r.snapshot.ObservedGeneration, external.Data)
		}
		if err := r.flush(ctx); err != nil {
			r.controllerLost(err)
			capabilitiesSent = false
			if err := r.deps.Clock.Sleep(ctx, backoff); err != nil {
				return err
			}
			backoff = nextBackoff(backoff, r.config.ReconnectMaximum)
		}
		if r.screenshot != nil {
			if _, screenshotErr := r.screenshot.RunOnce(ctx); screenshotErr != nil && ctx.Err() == nil {
				r.event("screenshot_execution_failed", r.snapshot.ObservedGeneration, map[string]any{"reason": screenshotErr.Error()})
			}
		}
		if retry != nil {
			if err := r.deps.Clock.Sleep(ctx, retryDelay); err != nil {
				return err
			}
			retryDelay = nextBackoff(retryDelay, r.config.ReconnectMaximum)
		} else if unassigned {
			if err := r.deps.Clock.Sleep(ctx, r.config.ReconnectMinimum); err != nil {
				return err
			}
		}
	}
}

// Reconcile applies one desired assignment. Older and exact duplicate desired
// generations are idempotent; only a durably HEALTHY exact duplicate can
// restore observed generation after reboot.
func (r *Reconciler) Reconcile(ctx context.Context, assignment playerclient.Assignment) error {
	generation, err := validateAssignment(assignment)
	if err != nil {
		return &RuntimeError{Kind: ErrInvalidAssignment, Operation: "validate assignment", Err: err}
	}
	if generation < r.snapshot.DesiredGenerationSeen {
		return nil
	}
	if generation > r.snapshot.DesiredGenerationSeen {
		r.stopSignals()
		r.stopAssets()
		r.snapshot.DesiredGenerationSeen = generation
	}
	if screen, ok := r.deps.Renderer.(renderer.ScreenRenderer); ok && assignment.ScreenPreferences != nil {
		screen.SetScreenPreferences(ctx, *assignment.ScreenPreferences)
	}

	accepted, err := r.deps.Journal.AcceptGeneration(generation, assignment.ReleaseDigest)
	if err != nil {
		return &RuntimeError{Kind: ErrActivationFailed, Generation: generation, Operation: "persist desired generation", Err: err}
	}
	if !accepted {
		attempt, attemptErr := r.deps.Journal.Attempt(generation)
		if attemptErr != nil || attempt.ReleaseDigest != assignment.ReleaseDigest {
			return nil
		}
		if attempt.State == StateHealthy {
			status, currentErr := r.deps.Renderer.Current(ctx)
			if currentErr == nil && status.Healthy && status.ReleaseDigest == assignment.ReleaseDigest {
				candidate := status.Candidate
				if candidate.ReleaseDigest != status.ReleaseDigest {
					candidate = r.lkg
				}
				if candidate.ReleaseDigest != status.ReleaseDigest {
					candidate = renderer.Candidate{ReleaseDigest: status.ReleaseDigest, Source: status.Path, Fit: "fit"}
				}
				r.restoreHealthy(generation, candidate, assignment.ID)
				r.syncSignals(ctx, assignment.DesiredGeneration, candidate, status.Current)
				r.activeDelivery = assignment.DeliveryMode
				// A cache-then-play assignment may have taken a signed
				// streaming fallback. Do not stop renewing its real source.
				if isLoopbackURL(candidate.Source) || slices.ContainsFunc(candidate.Schedule, func(item renderer.ScheduleItem) bool {
					return isLoopbackURL(item.Source)
				}) {
					r.activeDelivery = DeliveryStream
				}
				return nil
			}
		}
	}

	r.stopSignals()
	r.stopAssets()
	// The placement feed belongs to the committed candidate; a new attempt
	// replaces it, and rollback or commit restarts it for the result.
	r.stopPlacements()
	if err := r.transition(generation, StateFetching, "fetch exact release", ""); err != nil {
		return err
	}
	envelope, err := r.deps.Controller.FetchRelease(ctx, assignment.ReleaseID)
	if err != nil {
		return r.fail(ctx, generation, "fetch release", err)
	}
	if envelope.ID != assignment.ReleaseID || envelope.Digest != assignment.ReleaseDigest {
		return r.fail(ctx, generation, "bind release", ErrReleaseBinding)
	}
	if assignment.PresentationKind != "" && envelope.Payload.PresentationMode() != assignment.PresentationKind {
		return r.fail(ctx, generation, "bind presentation", ErrReleaseBinding)
	}
	if err := release.Verify(envelope, r.config.PublisherKeyID, r.config.PublisherPublicKey, r.config.Capabilities.ProtocolVersion); err != nil {
		return r.fail(ctx, generation, "verify release", err)
	}
	if err := r.checkProfile(envelope, assignment.DeliveryMode); err != nil {
		return r.fail(ctx, generation, "check player profile", err)
	}

	delivery := assignment.DeliveryMode
	candidate, revoke, err := r.materialize(ctx, envelope, delivery)
	if errors.Is(err, ErrInsufficientCapacity) && delivery == DeliveryCacheThenPlay && r.deps.Streamer != nil &&
		envelope.Payload.AllowsDeliveryMode(DeliveryStream) && envelope.Payload.PresentationMode() != release.PresentationComposition {
		delivery = DeliveryStream
		candidate, revoke, err = r.materialize(ctx, envelope, delivery)
	}
	if err != nil {
		return r.fail(ctx, generation, "materialize release", err)
	}
	keepSource := false
	defer func() {
		if !keepSource && revoke != nil {
			revoke()
		}
	}()
	if assignment.RemoteInput && (assignment.ShowQR || candidate.Kind == release.PresentationWeb) {
		remoteController, ok := r.deps.Controller.(RemoteController)
		if !ok {
			return r.fail(ctx, generation, "create remote session", errors.New("controller does not support remote input"))
		}
		session, sessionErr := remoteController.CreateRemoteSession(ctx, assignment.DesiredGeneration)
		if sessionErr != nil {
			return r.fail(ctx, generation, "create remote session", sessionErr)
		}
		candidate.Remote = &renderer.RemoteDescriptor{SessionID: session.ID, Generation: assignment.DesiredGeneration, URL: session.RemoteURL, ShowQR: session.ShowQR, ExpiresAt: session.ExpiresAt}
	}
	r.snapshot.CandidateDigest = candidate.ReleaseDigest
	r.snapshot.PresentationKind = candidate.Kind
	if err := r.transition(generation, StatePrepared, "prepare renderer", ""); err != nil {
		return r.fail(ctx, generation, "persist prepared", err)
	}
	if candidate.AppAccess && r.config.AppAssetsURL != "" {
		candidate.LaunchAssets = func() *renderer.AppAssetBridge {
			return r.startAssets(ctx, assignment, candidate)
		}
	}
	if err := r.deps.Renderer.Prepare(ctx, candidate); err != nil {
		return r.fail(ctx, generation, "prepare renderer", err)
	}
	if err := r.transition(generation, StateRendering, "start candidate", ""); err != nil {
		return r.fail(ctx, generation, "persist rendering", err)
	}
	if err := r.deps.Renderer.Start(ctx, candidate); err != nil {
		if candidate.AppAccess {
			err = errors.Join(errAppLaunch, err)
		}
		return r.fail(ctx, generation, "start renderer", err)
	}
	r.snapshot.RenderingDigest = candidate.ReleaseDigest
	if err := r.transition(generation, StateProbation, "fixed probation", ""); err != nil {
		return r.fail(ctx, generation, "persist probation", err)
	}
	if err := r.deps.Clock.Sleep(ctx, r.config.Probation); err != nil {
		return r.fail(ctx, generation, "wait probation", err)
	}
	status, err := r.deps.Renderer.Health(ctx, candidate)
	if err != nil || !status.Healthy || status.ReleaseDigest != candidate.ReleaseDigest {
		if err == nil {
			err = errors.New("renderer did not report the exact candidate healthy")
		}
		if candidate.AppAccess {
			err = errors.Join(errAppLaunch, err)
		}
		return r.fail(ctx, generation, "verify probation", err)
	}
	if err := r.transition(generation, StateCommitting, "commit candidate", ""); err != nil {
		return r.fail(ctx, generation, "persist commit intent", err)
	}
	if err := r.deps.Renderer.Commit(ctx, candidate); err != nil {
		return r.fail(ctx, generation, "commit renderer", err)
	}
	if err := r.transition(generation, StateHealthy, "activate candidate", "healthy after fixed probation"); err != nil {
		return r.fail(ctx, generation, "persist healthy activation", err)
	}

	previousRevoke := r.activeRevoke
	r.activeRevoke = revoke
	r.activeDelivery = delivery
	keepSource = true
	if previousRevoke != nil {
		previousRevoke()
	}
	clear(r.placementMedia)
	r.restoreHealthy(generation, candidate, assignment.ID)
	r.snapshot.CurrentContent = status.Current
	r.syncSignals(ctx, assignment.DesiredGeneration, candidate, status.Current)
	r.condition("PlaybackHealthy", true, "CandidateCommitted", "")
	r.event("release_healthy", generation, map[string]any{"releaseDigest": candidate.ReleaseDigest})
	return nil
}

func validateAssignment(assignment playerclient.Assignment) (uint64, error) {
	if assignment.ID == "" || assignment.ReleaseID == "" || assignment.ReleaseDigest == "" || assignment.DesiredGeneration <= 0 || assignment.ExpectedGeneration < 0 {
		return 0, errors.New("identity, release binding, and positive desired generation are required")
	}
	if assignment.DeliveryMode != DeliveryStream && assignment.DeliveryMode != DeliveryCacheThenPlay {
		return 0, errors.New("unsupported delivery mode")
	}
	if err := release.ValidateDigest(assignment.ReleaseDigest); err != nil {
		return 0, err
	}
	return uint64(assignment.DesiredGeneration), nil
}

func (r *Reconciler) checkProfile(envelope release.EnvelopeV1, mode string) error {
	if r.config.PresentationMode != "" && envelope.Payload.PresentationMode() != r.config.PresentationMode {
		return fmt.Errorf("%w: node is locked to %q presentation", ErrIncompatibleRelease, r.config.PresentationMode)
	}
	if !envelope.Payload.AllowsDeliveryMode(mode) {
		return fmt.Errorf("%w: delivery mode %q", ErrIncompatibleRelease, mode)
	}
	for _, feature := range envelope.Payload.RequiredFeatures {
		if !slices.Contains(r.config.Features, feature) {
			return fmt.Errorf("%w: required feature %q", ErrIncompatibleRelease, feature)
		}
	}
	if kind := envelope.Payload.PresentationMode(); kind == release.PresentationMedia || kind == release.PresentationMediaSchedule || kind == release.PresentationComposition {
		for _, artifact := range envelope.Payload.Artifacts {
			if len(r.config.AcceptedMediaTypes) > 0 && !slices.Contains(r.config.AcceptedMediaTypes, artifact.MediaType) {
				return fmt.Errorf("%w: media type %q", ErrIncompatibleRelease, artifact.MediaType)
			}
		}
	}
	return nil
}

func (r *Reconciler) materialize(ctx context.Context, envelope release.EnvelopeV1, mode string) (renderer.Candidate, func(), error) {
	kind := envelope.Payload.PresentationMode()
	candidate := renderer.Candidate{Kind: kind, ReleaseDigest: envelope.Digest}
	if kind == release.PresentationWeb {
		web, ok := envelope.Payload.WebPresentation()
		if !ok || mode != DeliveryStream {
			return candidate, nil, fmt.Errorf("%w: web requires stream delivery", ErrIncompatibleRelease)
		}
		candidate.WebURL, candidate.AppAccess, candidate.MediaID = web.URL, web.AppAccess, web.MediaID
		return candidate, nil, nil
	}
	if kind == release.PresentationMedia {
		playback, ok := envelope.Payload.MediaPlayback()
		if !ok || len(envelope.Payload.Artifacts) == 0 {
			return candidate, nil, ErrIncompatibleRelease
		}
		candidate.AssetID = playback.AssetID
		candidate.Display = playback.Display
		candidate.MediaID = wireString(playback, "mediaId")
		candidate.Fit, candidate.Loop, candidate.Muted, candidate.Volume = playback.Fit, playback.Loop, playback.Muted, playback.Volume
		candidate.ImageDurationSecond, candidate.Orientation = playback.ImageDurationSecond, playback.Orientation
		artifact := envelope.Payload.Artifacts[0]
		candidate.MediaType = artifact.MediaType
		if mode == DeliveryStream {
			if r.deps.Streamer == nil {
				return candidate, nil, ErrUnsafeStreamSource
			}
			source, revoke, err := r.deps.Streamer.Open(ctx, artifact.Digest, r.config.StreamTTL)
			if err != nil {
				return candidate, nil, err
			}
			if !isLoopbackURL(source) {
				if revoke != nil {
					revoke()
				}
				return candidate, nil, ErrUnsafeStreamSource
			}
			candidate.Source = source
			return candidate, revoke, nil
		}
	} else if kind == release.PresentationMediaSchedule {
		schedule, ok := envelope.Payload.MediaSchedulePlayback()
		if !ok {
			return candidate, nil, ErrIncompatibleRelease
		}
		windowStart, err := time.Parse(time.RFC3339Nano, schedule.Window.StartsAt)
		if err != nil {
			return candidate, nil, err
		}
		windowEnd, err := time.Parse(time.RFC3339Nano, schedule.Window.EndsAt)
		if err != nil {
			return candidate, nil, err
		}
		candidate.Timezone, candidate.WindowStart, candidate.WindowEnd = schedule.Timezone, windowStart, windowEnd
		candidate.Schedule = make([]renderer.ScheduleItem, 0, len(schedule.Items))
		var revokes []func()
		revokeAll := func() {
			for _, revoke := range revokes {
				revoke()
			}
		}
		keepRevokes := false
		defer func() {
			if !keepRevokes {
				revokeAll()
			}
		}()
		for _, item := range schedule.Items {
			start, parseErr := time.Parse(time.RFC3339Nano, item.StartsAt)
			if parseErr != nil {
				return candidate, nil, parseErr
			}
			end, parseErr := time.Parse(time.RFC3339Nano, item.EndsAt)
			if parseErr != nil {
				return candidate, nil, parseErr
			}
			resolved := renderer.ScheduleItem{ID: item.ID, AssetID: wireString(item, "assetId"), MediaID: wireString(item, "mediaId"), StartsAt: start, EndsAt: end, MediaType: item.MediaType, Fit: item.Fit, Loop: item.Loop, Muted: item.Muted, Volume: item.Volume, ImageDurationSecond: item.ImageDurationSecond, Orientation: item.Orientation, Display: item.Display}
			if item.Web != nil {
				resolved.WebURL = item.Web.URL
			} else if mode == DeliveryStream {
				if r.deps.Streamer == nil {
					return candidate, nil, ErrUnsafeStreamSource
				}
				source, revoke, openErr := r.deps.Streamer.Open(ctx, item.ArtifactDigest, r.config.StreamTTL)
				if openErr != nil {
					return candidate, nil, openErr
				}
				if !isLoopbackURL(source) {
					if revoke != nil {
						revoke()
					}
					return candidate, nil, ErrUnsafeStreamSource
				}
				resolved.Source = source
				if revoke != nil {
					revokes = append(revokes, revoke)
				}
			}
			if mode == DeliveryStream {
				candidate.Schedule = append(candidate.Schedule, resolved)
			}
		}
		if mode == DeliveryStream {
			keepRevokes = true
			return candidate, revokeAll, nil
		}
	} else if kind == release.PresentationComposition {
		// Composition media is always cached, whatever the delivery mode, so
		// layers keep playing without renewing stream grants.
		composition, ok := envelope.Payload.CompositionPlayback()
		if !ok {
			return candidate, nil, ErrIncompatibleRelease
		}
		candidate.Composition = &composition
	} else {
		return candidate, nil, ErrIncompatibleRelease
	}

	referenced := make(map[string]bool, len(envelope.Payload.Artifacts))
	pinCandidate(referenced, r.lkg)
	requiredFiles := make(map[string]int64)
	missing := make([]release.Artifact, 0, len(envelope.Payload.Artifacts))
	var required int64
	objects := make(map[string]localcas.Object, len(envelope.Payload.Artifacts))
	for _, item := range envelope.Payload.Artifacts {
		if _, hit := objects[item.Digest]; hit || requiredFiles[item.Digest] > 0 {
			continue
		}
		referenced[item.Digest] = true
		object, statErr := r.cachedObject(ctx, item.Digest)
		if statErr == nil && object.Digest == item.Digest && object.Size == item.Size {
			objects[item.Digest] = object
			continue
		}
		missing = append(missing, item)
		requiredFiles[item.Digest] = item.Size
		if item.Size > 0 && required > (1<<63-1)-item.Size {
			return candidate, nil, ErrInsufficientCapacity
		}
		required += item.Size
	}
	var plan localcas.CachePlan
	if len(missing) != 0 {
		var err error
		plan, err = r.prepareCache(ctx, referenced, requiredFiles, required)
		if err != nil {
			return candidate, nil, err
		}
	}
	for _, item := range missing {
		metadata, err := r.deps.Controller.HeadArtifact(ctx, item.Digest)
		if err != nil {
			return candidate, nil, err
		}
		object, err := r.download(ctx, item, metadata, plan)
		if err != nil {
			return candidate, nil, err
		}
		objects[item.Digest] = object
	}
	if kind == release.PresentationMediaSchedule {
		schedule, ok := envelope.Payload.MediaSchedulePlayback()
		if !ok {
			return candidate, nil, ErrIncompatibleRelease
		}
		for _, item := range schedule.Items {
			start, parseErr := time.Parse(time.RFC3339Nano, item.StartsAt)
			if parseErr != nil {
				return candidate, nil, parseErr
			}
			end, parseErr := time.Parse(time.RFC3339Nano, item.EndsAt)
			if parseErr != nil {
				return candidate, nil, parseErr
			}
			resolved := renderer.ScheduleItem{
				ID: item.ID, AssetID: wireString(item, "assetId"), MediaID: wireString(item, "mediaId"), StartsAt: start, EndsAt: end, MediaType: item.MediaType,
				Fit: item.Fit, Loop: item.Loop, Muted: item.Muted, Volume: item.Volume,
				ImageDurationSecond: item.ImageDurationSecond, Orientation: item.Orientation, Display: item.Display,
			}
			if item.Web != nil {
				resolved.WebURL = item.Web.URL
			} else {
				resolved.Source = objects[item.ArtifactDigest].Path
				if resolved.Source == "" {
					return candidate, nil, errors.New("CAS committed object has no renderer path")
				}
			}
			candidate.Schedule = append(candidate.Schedule, resolved)
		}
		candidate.Timezone = schedule.Timezone
		candidate.WindowStart, _ = time.Parse(time.RFC3339Nano, schedule.Window.StartsAt)
		candidate.WindowEnd, _ = time.Parse(time.RFC3339Nano, schedule.Window.EndsAt)
		return candidate, nil, nil
	}
	if kind == release.PresentationComposition {
		candidate.CompositionMedia = make(map[string]string, len(objects))
		for digest, object := range objects {
			if object.Path == "" {
				return candidate, nil, errors.New("CAS committed object has no renderer path")
			}
			candidate.CompositionMedia[digest] = object.Path
		}
		return candidate, nil, nil
	}
	artifact := envelope.Payload.Artifacts[0]
	candidate.Source = objects[artifact.Digest].Path
	if candidate.Source == "" {
		return candidate, nil, errors.New("CAS committed object has no renderer path")
	}
	return candidate, nil, nil
}

func (r *Reconciler) download(ctx context.Context, artifact release.Artifact, metadata playerclient.ArtifactMetadata, plan localcas.CachePlan) (localcas.Object, error) {
	if metadata.Size != artifact.Size {
		return localcas.Object{}, ErrReleaseBinding
	}
	if disk, ok := r.deps.CAS.(*localcas.Store); ok {
		plan.Prefetch, plan.Required = artifact.Digest, artifact.Size
		fill := func(dst io.WriterAt, offset int64) error {
			var span *playerclient.ByteRange
			if offset > 0 {
				span = &playerclient.ByteRange{Start: offset}
			}
			content, err := r.deps.Controller.GetArtifact(ctx, artifact.Digest, span, metadata.ETag)
			if err != nil {
				return err
			}
			if content.Body == nil {
				return ErrReleaseBinding
			}
			defer content.Body.Close()
			if content.Size != artifact.Size-offset || content.Partial != (span != nil) || span != nil &&
				(content.ETag != metadata.ETag || metadata.ETag == "" || content.ContentRange != fmt.Sprintf("bytes %d-%d/%d", offset, artifact.Size-1, artifact.Size)) {
				return ErrReleaseBinding
			}
			_, err = io.CopyN(io.NewOffsetWriter(dst, offset), &downloadCounter{content.Body, &r.assets}, content.Size)
			return err
		}
		obj, err := disk.ResumePut(ctx, plan, nil, fill)
		// Control may now send only 304s. Don't strand an assignment on
		// a damaged saved prefix: re-admit the full file exactly once.
		if errors.Is(err, localcas.ErrDamagedResume) && ctx.Err() == nil {
			obj, err = disk.ResumePut(ctx, plan, nil, fill)
		}
		return obj, r.cacheFailure(err)
	}
	content, err := r.deps.Controller.GetArtifact(ctx, artifact.Digest, nil, metadata.ETag)
	if err != nil {
		return localcas.Object{}, err
	}
	if content.Body == nil {
		return localcas.Object{}, errors.New("artifact response body is missing")
	}
	if content.Partial || content.Size != artifact.Size {
		_ = content.Body.Close()
		return localcas.Object{}, ErrReleaseBinding
	}
	object, putErr := r.deps.CAS.Put(io.LimitReader(content.Body, artifact.Size), artifact.Digest)
	closeErr := content.Body.Close()
	if putErr != nil {
		return localcas.Object{}, putErr
	}
	if closeErr != nil {
		return localcas.Object{}, closeErr
	}
	if object.Digest != artifact.Digest || object.Size != artifact.Size {
		return localcas.Object{}, ErrReleaseBinding
	}
	return object, nil
}

func isLoopbackURL(source string) bool {
	parsed, err := url.Parse(source)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Host == "" {
		return false
	}
	host := parsed.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (r *Reconciler) transition(generation uint64, state, intent, outcome string) error {
	if err := r.deps.Journal.RecordTransition(generation, state, intent, outcome); err != nil {
		return &RuntimeError{Kind: ErrActivationFailed, Generation: generation, Operation: "persist " + strings.ToLower(state), Err: err}
	}
	return nil
}

func (r *Reconciler) fail(ctx context.Context, generation uint64, operation string, cause error) error {
	r.stopAssets()
	failure := &RuntimeError{Kind: ErrActivationFailed, Generation: generation, Operation: operation, Err: cause}
	r.condition("PlaybackHealthy", false, "CandidateFailed", fmt.Sprintf("%s: %v", operation, cause))
	r.event("release_failed", generation, map[string]any{"operation": operation})
	// A failed staging attempt can leave the committed output untouched.
	// Once a candidate actually replaced it, rollback must launch it again.
	canKeep := r.snapshot.RenderingDigest == r.lkg.ReleaseDigest && r.snapshot.CandidateDigest != r.lkg.ReleaseDigest
	r.snapshot.CandidateDigest = ""
	if r.rollback(ctx, generation, operation, canKeep) {
		return failure
	}
	r.stopActive(ctx)
	_ = r.deps.Journal.RecordTransition(generation, StateSafe, "stop playback", operation)
	r.condition("SafeMode", true, "NoUsableLastKnownGood", "")
	r.event("safe_mode_entered", generation, nil)
	return &RuntimeError{Kind: ErrSafeMode, Generation: generation, Operation: operation, Err: failure}
}

func (r *Reconciler) rollback(ctx context.Context, generation uint64, outcome string, canKeep bool) bool {
	if r.lkg.ReleaseDigest == "" || (r.lkg.Source == "" && len(r.lkg.Schedule) == 0 && r.lkg.Kind != release.PresentationWeb && r.lkg.Kind != release.PresentationComposition) {
		return false
	}
	if canKeep {
		current, err := r.deps.Renderer.Current(ctx)
		canKeep = err == nil && current.Healthy && current.ReleaseDigest == r.lkg.ReleaseDigest
	}
	if !canKeep {
		if err := r.deps.Renderer.Prepare(ctx, r.lkg); err != nil {
			return false
		}
		if err := r.deps.Renderer.Start(ctx, r.lkg); err != nil {
			return false
		}
		status, err := r.deps.Renderer.Health(ctx, r.lkg)
		if err != nil || !status.Healthy || status.ReleaseDigest != r.lkg.ReleaseDigest {
			return false
		}
		if err := r.deps.Renderer.Commit(ctx, r.lkg); err != nil {
			return false
		}
	}
	if err := r.deps.Journal.RecordTransition(generation, StateRolledBack, r.lkg.ReleaseDigest, outcome); err != nil {
		return false
	}
	r.snapshot.PresentationKind = r.lkg.Kind
	r.snapshot.RenderingDigest = r.lkg.ReleaseDigest
	r.snapshot.HealthyDigest = r.lkg.ReleaseDigest
	r.snapshot.LastKnownGoodDigest = r.lkg.ReleaseDigest
	r.snapshot.Safe = false
	r.condition("SafeMode", false, "LastKnownGoodRestored", "")
	r.condition("PlaybackHealthy", true, "RolledBackToLastKnownGood", "")
	r.event("release_rolled_back", generation, map[string]any{"releaseDigest": r.lkg.ReleaseDigest})
	r.syncPlacements(r.lkgAssignment, r.lkg)
	return true
}

func (r *Reconciler) restoreHealthy(generation uint64, candidate renderer.Candidate, assignmentID string) {
	if r.unknownPlayback {
		r.recovered, r.unknownPlayback = true, false
	}
	r.snapshot.ObservedGeneration = generation
	r.snapshot.PresentationKind = candidate.Kind
	r.snapshot.RenderingDigest = candidate.ReleaseDigest
	r.snapshot.CandidateDigest = ""
	r.snapshot.HealthyDigest = candidate.ReleaseDigest
	r.snapshot.LastKnownGoodDigest = candidate.ReleaseDigest
	r.snapshot.Safe = false
	r.condition("SafeMode", false, "HealthyReleaseActive", "")
	// Rollback must never remint an obsolete assignment's bridge, including
	// when the committed candidate came from the renderer on recovery.
	candidate.LaunchAssets = nil
	r.placementMu.Lock()
	r.lkg = candidate
	r.placementMu.Unlock()
	r.lkgAssignment = assignmentID
	if f := r.assets.live.Load(); f != nil {
		// The previous candidate and its placements are no longer rollback
		// targets. In particular, a damaged old file can now be replaced.
		f.mu.Lock()
		f.pins = nil
		f.mu.Unlock()
	}
	r.syncPlacements(assignmentID, candidate)
}

func (r *Reconciler) renewActive(ctx context.Context) error {
	if r.activeDelivery != DeliveryStream {
		return nil
	}
	if r.deps.Streamer == nil {
		return ErrUnsafeStreamSource
	}
	if r.lkg.Source != "" {
		return r.deps.Streamer.Renew(ctx, r.lkg.Source, r.config.StreamTTL)
	}
	for _, item := range r.lkg.Schedule {
		if item.Source != "" {
			if err := r.deps.Streamer.Renew(ctx, item.Source, r.config.StreamTTL); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Reconciler) stopActive(ctx context.Context) {
	r.stopAssets()
	r.stopSignals()
	r.stopPlacements()
	_ = r.deps.Renderer.Stop(ctx)
	if r.activeRevoke != nil {
		r.activeRevoke()
		r.activeRevoke = nil
	}
	r.activeDelivery = ""
	r.snapshot.RenderingDigest = ""
	r.snapshot.HealthyDigest = ""
	r.snapshot.PresentationKind = ""
	r.snapshot.Safe = true
	r.snapshot.CurrentContent = nil
}

// inspectActive reports confirmed renderer death, not a failed health probe.
func (r *Reconciler) inspectActive(ctx context.Context) (dead bool) {
	if r.lkg.ReleaseDigest == "" {
		return false
	}
	status, err := r.deps.Renderer.Health(ctx, r.lkg)
	healthy := err == nil && status.Healthy && status.ReleaseDigest == r.lkg.ReleaseDigest
	dead = err == nil && !status.Healthy && status.ReleaseDigest == r.lkg.ReleaseDigest
	if dead {
		r.condition("PlaybackHealthy", false, "ActiveRendererDied", "")
	} else if !healthy {
		r.condition("PlaybackHealthy", false, "ActiveRendererUnhealthy", "")
	} else {
		r.condition("PlaybackHealthy", true, "ActiveRendererHealthy", "")
	}
	if r.signals != nil {
		r.signals.unhealthy.Store(!healthy)
		if healthy {
			r.signals.observe(status.Current)
		} else {
			state := map[string]any{"kind": r.lkg.Kind, "state": playerclient.ContentStateStale}
			if status.Current != nil && status.Current.ReleaseDigest == r.lkg.ReleaseDigest && status.Current.ItemID != "" {
				state["itemId"] = status.Current.ItemID
			}
			r.signals.publish(state, "")
		}
	}
	r.snapshot.CurrentContent = status.Current
	return dead
}

func (r *Reconciler) controllerLost(err error) {
	if accessDenied(err) {
		r.stopAssets()
	}
	if r.snapshot.ControllerAvailable || r.conditions["ControllerAvailable"].Reason == "" {
		r.event("controller_lost", 0, nil)
	}
	r.snapshot.ControllerAvailable = false
	r.condition("ControllerAvailable", false, "ConnectionLost", err.Error())
}

func (r *Reconciler) controllerRestored() {
	if !r.snapshot.ControllerAvailable {
		r.event("controller_restored", 0, nil)
	}
	r.snapshot.ControllerAvailable = true
	r.condition("ControllerAvailable", true, "Connected", "")
}

func (r *Reconciler) condition(kind string, status bool, reason, message string) {
	if utf8.RuneCountInString(message) > r.config.MaxMessageRunes {
		message = string([]rune(message)[:r.config.MaxMessageRunes])
	}
	r.conditions[kind] = playerclient.Condition{Type: kind, Status: status, Reason: reason, Message: message}
}

func (r *Reconciler) event(kind string, generation uint64, data map[string]any) {
	r.eventSeq++
	sequence := r.eventSeq
	event := playerclient.NodeEvent{ID: eventUUID(r.epoch, sequence), Epoch: r.epoch, Sequence: int64(sequence), Type: kind, OccurredAt: r.deps.Clock.Now(), Data: data}
	if event.Data == nil {
		event.Data = make(map[string]any)
	}
	if r.snapshot.PresentationKind != "" {
		event.Data["presentationKind"] = r.snapshot.PresentationKind
	}
	if generation > 0 {
		event.Data["generation"] = generation
	}
	if len(r.events) == r.config.MaxEvents {
		dropped := r.events[0].Sequence
		r.events = r.events[1:]
		event.CoversThrough = dropped
	}
	r.events = append(r.events, event)
}

func (r *Reconciler) flush(ctx context.Context) error {
	r.reportAssets()
	r.reportSeq++
	if err := r.deps.Journal.SetEventProgress(r.epoch, r.reportSeq, r.watermark); err != nil {
		return err
	}
	if status, err := r.deps.Renderer.Current(ctx); err == nil {
		r.snapshot.CurrentContent = status.Current
	} else if r.snapshot.CurrentContent != nil {
		stale := *r.snapshot.CurrentContent
		stale.State = playerclient.ContentStateStale
		stale.TransitionedAt = r.deps.Clock.Now().UTC()
		r.snapshot.CurrentContent = &stale
	}
	conditions := make([]playerclient.Condition, 0, len(r.conditions))
	keys := make([]string, 0, len(r.conditions))
	for key := range r.conditions {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if len(keys) > r.config.MaxConditions {
		keys = keys[:r.config.MaxConditions]
	}
	for _, key := range keys {
		conditions = append(conditions, r.conditions[key])
	}
	var display *protocol.DisplayMetrics
	if screen, ok := r.deps.Renderer.(renderer.ScreenRenderer); ok {
		display = screen.Display(ctx)
	}
	report := playerclient.NodeReport{
		EventEpoch: r.epoch, Sequence: int64(r.reportSeq), Display: display,
		DesiredGenerationSeen: int64(r.snapshot.DesiredGenerationSeen), ObservedGeneration: int64(r.snapshot.ObservedGeneration),
		PresentationKind:       r.snapshot.PresentationKind,
		RenderingReleaseDigest: stringPointer(r.snapshot.RenderingDigest), CandidateReleaseDigest: stringPointer(r.snapshot.CandidateDigest),
		HealthyReleaseDigest: stringPointer(r.snapshot.HealthyDigest), LastKnownGoodReleaseDigest: stringPointer(r.snapshot.LastKnownGoodDigest),
		CurrentContent: r.snapshot.CurrentContent, Conditions: conditions,
	}
	if _, err := r.deps.Controller.Report(ctx, report, stableKey(r.epoch, "report", r.reportSeq)); err != nil {
		return err
	}
	if len(r.events) == 0 {
		return nil
	}
	count := min(len(r.events), r.config.MaxEventBatch)
	batch := slices.Clone(r.events[:count])
	ack, err := r.deps.Controller.AppendEvents(ctx, playerclient.EventBatch{Epoch: r.epoch, Events: batch}, stableKey(r.epoch, "events", uint64(batch[len(batch)-1].Sequence)))
	if err != nil {
		return err
	}
	last := uint64(batch[len(batch)-1].Sequence)
	if ack.Epoch != r.epoch || ack.AcknowledgedThrough < int64(r.watermark) || uint64(ack.AcknowledgedThrough) > last {
		return errors.New("invalid event acknowledgement")
	}
	r.watermark = uint64(ack.AcknowledgedThrough)
	remove := 0
	for remove < len(r.events) && uint64(r.events[remove].Sequence) <= r.watermark {
		remove++
	}
	r.events = r.events[remove:]
	if err := r.deps.Journal.SetEventProgress(r.epoch, r.reportSeq, r.watermark); err != nil {
		return err
	}
	if listener, ok := r.deps.Hooks.(interface {
		EventsAcknowledged([]playerclient.NodeEvent)
	}); ok && remove > 0 {
		listener.EventsAcknowledged(batch[:remove])
	}
	return nil
}

func stableKey(epoch, kind string, sequence uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", epoch, kind, sequence)))
	return hex.EncodeToString(sum[:])
}

func eventUUID(epoch string, sequence uint64) string {
	namespace, err := hex.DecodeString(strings.ReplaceAll(epoch, "-", ""))
	if err != nil || len(namespace) != 16 {
		sum := sha256.Sum256([]byte(epoch))
		namespace = sum[:16]
	}
	hash := sha1.New()
	_, _ = hash.Write(namespace)
	_, _ = hash.Write([]byte(fmt.Sprintf("event:%d", sequence)))
	id := hash.Sum(nil)[:16]
	id[6] = (id[6] & 0x0f) | 0x50
	id[8] = (id[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(id)
	return encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
}

func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	result := value
	return &result
}
func wireString(value any, key string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return ""
	}
	var result string
	if err := json.Unmarshal(fields[key], &result); err != nil {
		return ""
	}
	return result
}
func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
func nextBackoff(current, maximum time.Duration) time.Duration {
	if current >= maximum || current > maximum-current {
		return maximum
	}
	return current * 2
}
