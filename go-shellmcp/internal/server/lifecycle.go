package server

import (
	"context"
	"errors"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/update"
)

type updateLaunch struct {
	binary  string // File replaced by the updater.
	program string // Program passed to exec after replacement.
	argv    []string
}

func directUpdateLaunch() (updateLaunch, error) {
	exe, err := os.Executable()
	return updateLaunch{binary: exe, program: exe, argv: os.Args}, err
}

// startUpdateLoop, when configured, builds an updater from environment
// variables and runs it in a goroutine. ctx cancellation triggers a clean
// shutdown of the loop (the updater returns on ctx.Done()). The loop is
// no-op when auto-update is disabled or no manifest URL is configured.
//
// Mirrors the Python shellmcp behavior: a successful update either
// executes cfg.RestartCmd (when set) or returns ErrRestartNeeded so an
// external supervisor can perform the swap.
func (s *Server) startUpdateLoop(ctx context.Context) {
	if s.cfg.DisableSelfUpdate {
		return
	}
	// The legacy Hub-manifest updater is retained only as an explicit opt-in.
	// Normal installs self-repair from public GitHub Releases; Hub runtime policy
	// overrides the autonomous latest-release fallback when available.
	if legacyManifestUpdateEnabled() {
		cfg := update.ConfigFromEnv()
		if !cfg.AutoUpdate || cfg.ManifestURL == "" {
			return
		}
		launch, err := currentUpdateLaunch()
		if err != nil {
			log.Printf("update: executable: %v", err)
			return
		}
		upd, err := update.New(cfg, parseBuildVersion(BuildVersion), launch.binary)
		if err != nil {
			log.Printf("update: init failed: %v", err)
			return
		}
		go func() {
			if err := upd.Run(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				log.Printf("legacy update: %v", err)
			}
		}()
		return
	}
	s.startGitHubLatestLoop(ctx)
}
func (s *Server) startGitHubLatestLoop(ctx context.Context) {
	if selfRepairDisabled() {
		return
	}
	interval := time.Hour
	if raw := strings.TrimSpace(os.Getenv("SHELLMCP_UPDATE_INTERVAL_S")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 60 {
			interval = time.Duration(n) * time.Second
		}
	}
	go func() {
		grace := time.NewTimer(30 * time.Second)
		defer grace.Stop()
		select {
		case <-ctx.Done():
			return
		case <-grace.C:
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if !s.selfRepairPolicySeen.Load() {
				s.triggerGitHubSelfRepair(0, update.DefaultGitHubReleaseRepo, true)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// A local pin limits the autonomous path. It cannot authorize skipping a
// release, just like the desired version sent by the authoritative Hub.
func resolveDesiredBuild(ctx context.Context, repo string) (int, error) {
	return resolveDesiredBuildBelow(ctx, repo, update.LatestBuildFromEnv())
}

func resolveDesiredBuildBelow(ctx context.Context, repo string, ceiling int) (int, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return update.NextGitHubBuild(cctx, repo, nil, parseBuildVersion(BuildVersion), ceiling)
}

func legacyManifestUpdateEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SHELLMCP_LEGACY_MANIFEST_UPDATE")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func (s *Server) triggerGitHubSelfRepair(ceiling int, repo string, autonomous bool) {
	if (!autonomous && ceiling <= 0) || s.cfg.DisableSelfUpdate || selfRepairDisabled() {
		return
	}
	current := parseBuildVersion(BuildVersion)
	if !autonomous && ceiling <= current {
		s.selfRepairDesired.Store(int64(ceiling))
		s.selfRepairState.Store("up_to_date")
		return
	}
	now := time.Now().Unix()
	last := s.selfRepairLastAttempt.Load()
	if s.selfRepairLastCeiling.Load() == int64(ceiling) && last > 0 && now-last < 600 {
		return
	}
	if !s.selfRepairBusy.CompareAndSwap(false, true) {
		return
	}
	s.selfRepairLastCeiling.Store(int64(ceiling))
	s.selfRepairLastAttempt.Store(now)
	s.selfRepairDesired.Store(int64(ceiling))
	s.selfRepairState.Store("pending")
	go func() {
		defer s.selfRepairBusy.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), update.SelfRepairTimeout())
		defer cancel()
		var desired int
		var err error
		if autonomous {
			desired, err = resolveDesiredBuild(ctx, repo)
			if s.selfRepairPolicySeen.Load() {
				s.selfRepairState.Store("policy_seen")
				return
			}
		} else {
			desired, err = resolveDesiredBuildBelow(ctx, repo, ceiling)
		}
		if err != nil {
			s.selfRepairState.Store("failed")
			log.Printf("self-repair: next published build check deferred: %v", err)
			return
		}
		if desired <= current {
			s.selfRepairState.Store("up_to_date")
			return
		}
		s.selfRepairDesired.Store(int64(desired))
		s.selfRepairState.Store("updating")
		launch, err := currentUpdateLaunch()
		if err != nil {
			s.selfRepairState.Store("failed")
			log.Printf("self-repair: executable: %v", err)
			return
		}
		cfg := update.GitHubReleaseConfig{Repo: repo, DesiredBuild: desired, CurrentBuild: parseBuildVersion(BuildVersion), CurrentExe: launch.binary}
		var resume func()
		defer func() {
			if resume != nil {
				resume()
			}
		}()
		if shouldReexecAfterSelfRepair(runtime.GOOS) {
			cfg.BeforeReplace = func(ctx context.Context) error {
				var err error
				resume, err = s.drainForSelfRepair(ctx)
				return err
			}
		}
		result, err := update.ApplyGitHubRelease(ctx, cfg)
		if err != nil {
			s.selfRepairState.Store("failed")
			log.Printf("self-repair: GitHub v%d failed: %v", desired, err)
			return
		}
		if !result.Updated {
			return
		}
		if result.NeedsHelper {
			s.selfRepairState.Store("staged")
			if err := update.ScheduleWindowsReplace(launch.binary, result.StagedPath, os.Args[1:]); err != nil {
				s.selfRepairState.Store("failed")
				log.Printf("self-repair: windows helper failed: %v", err)
				return
			}
			s.selfRepairState.Store("restart_scheduled")
			log.Printf("self-repair: staged GitHub release v%d asset=%s sha256=%s; Windows restart task scheduled", desired, result.Asset, result.ArchiveSHA)
			time.Sleep(250 * time.Millisecond)
			os.Exit(update.WindowsSelfRepairExitCode)
		}
		s.selfRepairState.Store("applied")
		log.Printf("self-repair: applied GitHub release v%d asset=%s sha256=%s", desired, result.Asset, result.ArchiveSHA)
		time.Sleep(250 * time.Millisecond)
		if shouldReexecAfterSelfRepair(runtime.GOOS) {
			// HAOS runs the agent as its add-on's main process. Replacing it
			// in place keeps the container alive without a Supervisor restart.
			// Android's existing unsupervised launch path also needs re-exec.
			if err := syscall.Exec(launch.program, launch.argv, os.Environ()); err != nil {
				s.selfRepairState.Store("failed")
				log.Printf("self-repair: exec updated binary: %v", err)
				if runtime.GOOS == "linux" {
					// Keep the old process available if exec fails. The normal
					// retry policy can attempt repair again after backoff.
					return
				}
			}
		}
		os.Exit(0)
	}()
}

func selfRepairDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SHELLMCP_SELF_REPAIR_DISABLE")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// shouldReexecAfterSelfRepair keeps the default supervisor-owned Linux
// restart contract and enables in-place restart only for explicit deployments.
func shouldReexecAfterSelfRepair(goos string) bool {
	if goos == "android" {
		return true
	}
	if goos != "linux" {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SHELLMCP_SELF_REPAIR_REEXEC")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// drainForSelfRepair fences admission before replacing an executable. A
// leased poll remains counted until its callback is registered and finished.
// If the deadline expires or exec returns, restore admission; never abandon
// an active callback (including its timeout and cancellation handler).
func (s *Server) drainForSelfRepair(ctx context.Context) (func(), error) {
	s.callbackMu.Lock()
	if s.callbackClosed || s.queueDraining {
		s.callbackMu.Unlock()
		return nil, errors.New("executor already draining or stopping")
	}
	s.queueDraining = true
	s.queueDrainPending = false
	s.callbackMu.Unlock()

	resume := func() { s.SetQueueDraining(false) }
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			resume()
			return nil, err
		}
		if s.ActiveCallbacks() == 0 {
			return resume, nil
		}
		select {
		case <-ctx.Done():
			resume()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
