package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// MinHeadlessSessionAdoptionVersion is the first daemon release that can adopt
// live headless session shims (protocol [6,6] via AdoptOptions.AdoptHeadless,
// introduced in v0.73.38). Installing any release older than this while live
// headless sessions exist would strand or kill those sessions on restart
// because older daemons quarantine [6,6] headless records as protocol_mismatch.
const MinHeadlessSessionAdoptionVersion = "v0.73.38"

// ErrHeadlessRollbackRefused is wrapped by HeadlessRollbackGuardError when a
// daemon update or rollback is refused to protect live headless sessions.
var ErrHeadlessRollbackRefused = errors.New("daemon: update refused by headless session adoption guard")

// HeadlessRollbackOverride configures the explicit override flag that allows
// installing a daemon release older than MinHeadlessSessionAdoptionVersion
// while live headless sessions exist.
//
// It is fail-closed: Allow must be true AND StrandSessions must explicitly
// name every live headless session on the host that the update will strand.
// Every honoured override is logged at Warn level.
type HeadlessRollbackOverride struct {
	// Allow explicitly opts out of the minimum headless-adoption version guard.
	Allow bool
	// StrandSessions names the live headless session IDs the operator
	// acknowledges will be stranded or killed by installing an older release.
	StrandSessions []string
}

// HeadlessRollbackGuardError reports that an update or rollback to a target
// release older than MinHeadlessSessionAdoptionVersion was refused while live
// headless sessions exist.
type HeadlessRollbackGuardError struct {
	TargetVersion     string
	MinVersion        string
	LiveSessions      []string
	MissingSessions   []string
	OverrideRequested bool
}

func (e *HeadlessRollbackGuardError) Error() string {
	if e == nil {
		return ErrHeadlessRollbackRefused.Error()
	}
	target := strings.TrimSpace(e.TargetVersion)
	if target == "" {
		target = "<unknown>"
	}
	if e.OverrideRequested {
		return fmt.Sprintf(
			"daemon update override refused: target release %s is older than minimum headless-adoption release %s and must explicitly name every live headless session it will strand (missing: %s; live: %s)",
			target,
			e.MinVersion,
			formatSessionIDList(e.MissingSessions),
			formatSessionIDList(e.LiveSessions),
		)
	}
	return fmt.Sprintf(
		"daemon update refused: target release %s is older than minimum headless-adoption release %s while live headless session(s) exist: %s",
		target,
		e.MinVersion,
		formatSessionIDList(e.LiveSessions),
	)
}

func (e *HeadlessRollbackGuardError) Unwrap() error {
	return ErrHeadlessRollbackRefused
}

func formatSessionIDList(ids []string) string {
	return "[" + strings.Join(ids, ", ") + "]"
}

type parsedSemver struct {
	parts      [3]int
	prerelease string
}

var strictSemverRE = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)

func parseStrictSemver(v string) (parsedSemver, bool) {
	m := strictSemverRE.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return parsedSemver{}, false
	}
	var out parsedSemver
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return parsedSemver{}, false
		}
		out.parts[i] = n
	}
	out.prerelease = m[4]
	return out, true
}

func versionAtLeast(candidate, minimum string) bool {
	cand, ok1 := parseStrictSemver(candidate)
	minVer, ok2 := parseStrictSemver(minimum)
	if !ok1 || !ok2 {
		return false
	}
	for i := 0; i < 3; i++ {
		if cand.parts[i] > minVer.parts[i] {
			return true
		}
		if cand.parts[i] < minVer.parts[i] {
			return false
		}
	}
	// Per semver, a pre-release of the minimum version is strictly older than
	// the final release (e.g. v0.73.38-rc.1 < v0.73.38).
	if minVer.prerelease == "" && cand.prerelease != "" {
		return false
	}
	return true
}

func sameVersion(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return true
	}
	pa, ok1 := parseStrictSemver(a)
	pb, ok2 := parseStrictSemver(b)
	if !ok1 || !ok2 {
		return false
	}
	return pa.parts == pb.parts && pa.prerelease == pb.prerelease
}

// MeetsHeadlessAdoptionVersion reports whether version is at or above
// MinHeadlessSessionAdoptionVersion. Unparseable versions and pre-releases of
// the minimum version fail closed (return false) because they cannot be proven
// capable of adopting live headless sessions.
func MeetsHeadlessAdoptionVersion(version string) bool {
	return versionAtLeast(version, MinHeadlessSessionAdoptionVersion)
}

func normalizeSessionIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		seen[id] = struct{}{}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// CheckHeadlessRollbackGuard enforces the headless session adoption floor for
// a daemon update or rollback to targetVersion.
//
//   - When no live headless sessions exist, any target version is allowed.
//   - When live headless sessions exist and targetVersion is at or above
//     MinHeadlessSessionAdoptionVersion, the update is allowed.
//   - When live headless sessions exist and targetVersion is below
//     MinHeadlessSessionAdoptionVersion (or unparseable), the update is refused
//     with a *HeadlessRollbackGuardError naming the live sessions and the
//     minimum version, unless override.Allow is true AND
//     override.StrandSessions explicitly names every live headless session.
//   - Every honoured override is logged at Warn level.
func CheckHeadlessRollbackGuard(
	targetVersion string,
	liveHeadlessSessions []string,
	override HeadlessRollbackOverride,
	logger *slog.Logger,
) error {
	return checkHeadlessRollbackGuard(targetVersion, liveHeadlessSessions, override, logger, true)
}

func checkHeadlessRollbackGuard(
	targetVersion string,
	liveHeadlessSessions []string,
	override HeadlessRollbackOverride,
	logger *slog.Logger,
	logOverride bool,
) error {
	live := normalizeSessionIDs(liveHeadlessSessions)
	if len(live) == 0 {
		return nil
	}
	if MeetsHeadlessAdoptionVersion(targetVersion) {
		return nil
	}
	if !override.Allow {
		return &HeadlessRollbackGuardError{
			TargetVersion: strings.TrimSpace(targetVersion),
			MinVersion:    MinHeadlessSessionAdoptionVersion,
			LiveSessions:  live,
		}
	}
	named := make(map[string]struct{}, len(override.StrandSessions))
	for _, raw := range override.StrandSessions {
		if id := strings.TrimSpace(raw); id != "" {
			named[id] = struct{}{}
		}
	}
	var missing []string
	for _, id := range live {
		if _, ok := named[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return &HeadlessRollbackGuardError{
			TargetVersion:     strings.TrimSpace(targetVersion),
			MinVersion:        MinHeadlessSessionAdoptionVersion,
			LiveSessions:      live,
			MissingSessions:   missing,
			OverrideRequested: true,
		}
	}
	if logOverride {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn(
			"daemon update: headless rollback guard overridden; installing release below minimum headless-adoption version",
			"targetVersion", strings.TrimSpace(targetVersion),
			"minHeadlessAdoptionVersion", MinHeadlessSessionAdoptionVersion,
			"strandedSessions", live,
		)
	}
	return nil
}

func isAdoptedHeadlessShim(entry adoptedShim) bool {
	if entry.controller != nil {
		return entry.controller.Workload() == sessionshim.WorkloadHeadless
	}
	if entry.workload != "" {
		return entry.workload == sessionshim.WorkloadHeadless
	}
	return entry.launched && entry.spec.Mode != interactiveRunMode
}

func isQuarantinedHeadlessShim(q sessionshim.QuarantinedSession) bool {
	if q.ProtocolMin == 0 || q.ProtocolMax == 0 {
		return false
	}
	_, err := shimwire.Negotiate(q.ProtocolMin, q.ProtocolMax, shimwire.HeadlessMin, shimwire.HeadlessMax)
	return err == nil
}

// LiveHeadlessSessions returns the sorted, deduplicated session IDs of all
// live headless (non-interactive) sessions currently supervised or held by
// this daemon across direct-owned spawner seats and session-shim lineages
// (adopted, launching, quarantined, and pending successor holds).
func (d *Daemon) LiveHeadlessSessions() []string {
	if d == nil {
		return nil
	}
	var ids []string
	if d.spawner != nil {
		for _, seat := range d.spawner.ActiveSeats() {
			if seat.Mode != interactiveRunMode {
				ids = append(ids, seat.Handle.SessionID)
			}
		}
	}
	if d.shims != nil {
		d.shims.mu.RLock()
		for id, entry := range d.shims.adopted {
			if isAdoptedHeadlessShim(entry) {
				sid := entry.handle.SessionID
				if sid == "" {
					sid = id.SessionID
				}
				ids = append(ids, sid)
			}
		}
		for id, entry := range d.shims.launching {
			if entry.mode != interactiveRunMode {
				sid := entry.handle.SessionID
				if sid == "" {
					sid = id.SessionID
				}
				ids = append(ids, sid)
			}
		}
		for _, q := range d.shims.quarantined {
			if isQuarantinedHeadlessShim(q) {
				ids = append(ids, q.SessionID)
			}
		}
		for id, hold := range d.shims.pendingHolds {
			if hold.record.Workload == sessionshim.WorkloadHeadless {
				sid := hold.record.SessionID
				if sid == "" {
					sid = id.SessionID
				}
				ids = append(ids, sid)
			}
		}
		d.shims.mu.RUnlock()
	}
	return normalizeSessionIDs(ids)
}
