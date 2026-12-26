package admin

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// AIDEV-NOTE: §14.2 golden tests for the redesigned status template.
// Per the spec these tests assert on the SERVER-RENDERED INITIAL
// MARKUP (data-* attributes, structural elements, empty-state
// branches) — never on JS-computed strings (verdict pill label,
// aggregate-notice headline). The Go test harness does not run JS,
// so the pill stays "STATUS" and the notice mount stays empty.
//
// Each fixture composes a representative htmlRenderModel and renders
// statusHTMLTemplate against it via the same code path renderStatus's
// HTML branch uses. Listener-bound startAdminServer is intentionally
// not used so these tests run in sandboxed CI environments without
// network access.
//
// These tests deliberately compose htmlRenderModel directly rather
// than exercising buildHTMLRenderModel; that wrapper's nil-vs-empty
// keyring snapshot convention is covered separately by
// TestBuildHTMLRenderModelAdoptionDetection in status_test.go.
// Splitting concerns keeps the rendering assertions independent of
// the server-config plumbing.

// renderHTMLForGolden runs statusHTMLTemplate.Execute against the
// supplied wrapper and returns the bytes. Mirrors renderStatus's HTML
// branch; if that path adds steps (a header, post-processing, etc.)
// they must be reflected here too.
func renderHTMLForGolden(t *testing.T, m htmlRenderModel) string {
	t.Helper()
	var buf bytes.Buffer
	if err := statusHTMLTemplate.Execute(&buf, m); err != nil {
		t.Fatalf("statusHTMLTemplate.Execute: %v", err)
	}
	return buf.String()
}

func TestGoldenHealthy(t *testing.T) {
	m := newHealthyModel()
	html := renderHTMLForGolden(t, m)

	mustContain(t, html,
		"<title>apt-cacher-ultra status</title>",
		`<meta http-equiv="refresh" content="60">`,
		`data-vital="cache" data-state="ok"`,
		`data-vital="suites" data-state="ok"`,
		`data-vital="adoptions" data-state="ok"`,
		`data-vital="gc" data-state="ok"`,
		`data-vital="active" data-state="ok"`,
		// Pre-paint theme hook in <head>.
		"acu-theme",
		// noscript fallback verdict.
		`id="verdict-label">STATUS<`,
		// Aggregate notice mount is present but empty.
		`id="adoptions-notice" class="notice-mount"`,
		// chip carries the count attribute the JS reads.
		`data-keyring-count="`,
	)
	// No vital cell should carry crit or warn in the healthy fixture.
	// Scoping to `data-vital="…" data-state=` avoids matching CSS
	// selectors inside the inline <style> block which legitimately
	// reference `data-state="crit"` etc.
	for _, k := range []string{"cache", "suites", "adoptions", "gc", "active"} {
		for _, bad := range []string{"crit", "warn"} {
			needle := `data-vital="` + k + `" data-state="` + bad + `"`
			if strings.Contains(html, needle) {
				t.Errorf("healthy fixture: vital %q unexpectedly carries data-state=%q", k, bad)
			}
		}
	}
	// Healthy fixture seeds 5 keys (4 bundled + 1 custom). Eyebrow
	// counts come from countBundled/Custom helpers via the template.
	if !strings.Contains(html, `data-keyring-count="5"`) {
		t.Errorf("expected chip count of 5 in healthy fixture; excerpt: %s", excerpt(html, "data-keyring-count=", 64))
	}
}

func TestGoldenWarmingUp(t *testing.T) {
	m := newWarmingUpModel()
	html := renderHTMLForGolden(t, m)

	// Body carries the JS-readable warm-up signals.
	mustContain(t, html,
		`data-uptime-seconds="60"`, // < 300
		`data-gc-runs="0"`,         // no GC run yet
		// Empty-state branch: "NO GC RUN YET"
		"NO GC RUN YET",
	)
	// GC vital should be stale; cache is also stale (no bytes yet).
	mustContain(t, html,
		`data-vital="gc" data-state="stale"`,
		`data-vital="cache" data-state="stale"`,
	)
	// Notice mount present, empty.
	mustContain(t, html, `id="adoptions-notice" class="notice-mount"`)
	// Adoptions panel — empty since startup branch.
	mustContain(t, html, "Empty since this process started.")
}

func TestGoldenWatchingLagging(t *testing.T) {
	m := newWatchingLaggingModel(3)
	html := renderHTMLForGolden(t, m)

	mustContain(t, html, `data-vital="suites" data-state="warn"`)
	// 3 suite rows with data-state="warn"
	if got := strings.Count(html, `<tr data-state="warn">`); got < 3 {
		t.Errorf("want at least 3 lagging-warn suite rows, got %d", got)
	}
	// The lagging annotation is rendered.
	mustContain(t, html, `class="lagging">(lagging`)
}

func TestGoldenDegradedGPG(t *testing.T) {
	m := newDegradedGPGModel()
	html := renderHTMLForGolden(t, m)

	// Adoptions vital marks crit.
	mustContain(t, html, `data-vital="adoptions" data-state="crit"`)
	// At least one adoption row with data-outcome="gpg_failed".
	if !strings.Contains(html, `data-outcome="gpg_failed"`) {
		t.Errorf("missing data-outcome=gpg_failed in adoption rows")
	}
	// Per spec: notice-mount placeholder must be present in markup
	// (JS fills it at runtime — Go test does not assert filled body).
	mustContain(t, html, `id="adoptions-notice" class="notice-mount"`)
	// Outcome badge must render with crit class for non-success.
	mustContain(t, html, `<span class="b b--crit">gpg_failed</span>`)
	// SPEC5 §10.5 recent_adoptions[].reason chip renders next to the
	// outcome badge, with the row carrying data-reason for CSS/JS hooks
	// and the chip itself carrying the human-readable tooltip.
	mustContain(t, html,
		`data-reason="untrusted_signer"`,
		`<span class="b b--neutral reason"`,
		`>untrusted_signer</span>`,
		"not in the host keyring", // verbatim substring of reasonTooltip("untrusted_signer")
	)
}

// Issue #14 (the hardening plan's Task 8): a pass that reaches its share of
// gc.max_tick_duration no longer ends the run, so a reached deadline is a
// busy cache's steady state while a backlog drains: the GC panel's
// *Deadline reached* badge is warn, not crit, and its tooltip says what to
// watch instead (Blobs reaped); a run that reached none stays ok.
func TestGoldenGCDeadlineReachedIsNotAFailure(t *testing.T) {
	m := newHealthyModel()
	gc := *m.GC
	gc.LastRunDeadlineReached = true
	m.GC = &gc
	html := renderHTMLForGolden(t, m)
	mustContain(t, html,
		`<span class="b b--warn" title="The last run stopped a pass at its share of gc.max_tick_duration.`,
		`normal while a busy cache drains a backlog. Look further only if Blobs reaped stays 0 run after run.">true</span>`,
	)
	if strings.Contains(html, `b--crit">true</span>`) {
		t.Error("the Deadline reached badge renders crit")
	}
	mustContain(t, renderHTMLForGolden(t, newHealthyModel()), `<span class="b b--ok">false</span>`)
}

// Issue #14 follow-up Tier 1c: the GC panel shows the last run's failed
// passes, a crit badge each ("none", ok, when none failed), the package
// rows sub-job D stripped and the representation rows the prune released;
// a failed pass makes the GC vital crit (the maintainer, 2026-11-09),
// where a reached deadline alone warns.
func TestGoldenGCShowsFailedPassesAndPrune(t *testing.T) {
	m := newHealthyModel()
	gc := *m.GC
	gc.LastRunFailedPasses = []string{"url_path", "blob"}
	gc.LastRunPackageListRowsDeleted = 70123
	gc.LastRunRepresentationRowsPruned = 456
	m.GC = &gc
	html := renderHTMLForGolden(t, m)
	mustContain(t, html,
		`data-vital="gc" data-state="crit"`,
		`<div class="k">Failed passes</div>`,
		`<span class="b b--crit" title="This pass failed on the last run: see WARN gc_tick_failed in the log.`,
		`>url_path</span>`,
		`>blob</span>`,
		`<div class="k">Package-list rows deleted</div>`,
		`<code>70123</code>`,
		`<div class="k">Representation rows pruned</div>`,
		`<code>456</code>`,
	)

	healthy := renderHTMLForGolden(t, newHealthyModel())
	mustContain(t, healthy,
		`data-vital="gc" data-state="ok"`,
		`<div class="k">Failed passes</div>`,
		`<span class="b b--ok">none</span>`,
	)
	if strings.Contains(healthy, `title="This pass failed on the last run`) {
		t.Error("a run with no failed pass renders a failed-pass badge")
	}
}

// TestGoldenMemberFetchFailedShowsMember verifies the redesigned
// adoptions row surfaces the failing member path + detail for a
// member_fetch_failed outcome — the operator-facing "why did adoption
// fail" signal (SPEC5 §10.5 recent_adoptions[].member_path / .detail).
func TestGoldenMemberFetchFailedShowsMember(t *testing.T) {
	m := newHealthyModel()
	m.RecentAdoptions = []adoptionEntry{
		{
			Host: "packages.icinga.com", SuitePath: "/ubuntu/dists/icinga-jammy",
			Outcome: "member_fetch_failed", Reason: "member_fetch_failed",
			MemberPath: "Contents-amd64", Detail: "served 114572 vs declared 1664594",
			CompletedUnixTime: 1_700_006_000, DurationSeconds: 0.2,
		},
	}
	html := renderHTMLForGolden(t, m)
	mustContain(t, html,
		`data-outcome="member_fetch_failed"`,
		`data-member="Contents-amd64"`,
		`>Contents-amd64</span>`,
		"served 114572 vs declared 1664594",
		// Outcome badge is crit and carries the explanatory tooltip.
		`<span class="b b--crit" title=`,
		`>member_fetch_failed</span>`,
	)
}

// TestGoldenNoticeHintsCoverNewOutcomes verifies the aggregate-notice
// JS hint map carries explicit guidance for the outcomes broken out of
// run_failed (member_fetch_failed, db_failed), rather than falling back
// to the generic "See per-row details below." The hint map is a static
// literal in the inline <script>, so it renders into every page.
func TestGoldenNoticeHintsCoverNewOutcomes(t *testing.T) {
	html := renderHTMLForGolden(t, newHealthyModel())
	mustContain(t, html,
		`'member_fetch_failed':{text:`,
		`'db_failed':{text:`,
	)
}

func TestGoldenKeyringEmptyDisabled(t *testing.T) {
	m := newHealthyModel()
	m.AdoptionEnabled = false
	m.Keyring = nil
	html := renderHTMLForGolden(t, m)

	mustContain(t, html,
		"ADOPTION DISABLED",
		// chip carries adoption-enabled=false.
		`data-adoption-enabled="false"`,
		// Empty block (non-crit) — class="empty" without empty--crit.
		`<div class="empty"><div class="empty__head">ADOPTION DISABLED`,
	)
	// Must NOT show the crit empty branch.
	mustNotContain(t, html, "NO GPG KEYS LOADED")
}

func TestGoldenKeyringEmptyEnabled(t *testing.T) {
	m := newHealthyModel()
	m.AdoptionEnabled = true
	m.Keyring = nil
	html := renderHTMLForGolden(t, m)

	mustContain(t, html,
		"NO GPG KEYS LOADED",
		`data-adoption-enabled="true"`,
		// Empty block carries the crit modifier class.
		`empty empty--crit`,
	)
	// The keyring chip <a> tag must itself carry data-state="crit" per
	// §5.1.1 (adoption enabled + zero keys). Scoping to the anchor
	// avoids matching the CSS rule selector inside the inline <style>.
	chip := extractTag(html, "<a", `class="chip"`)
	if chip == "" {
		t.Fatalf("could not locate <a class=\"chip\"> anchor; html excerpt: %s", excerpt(html, `class="chip"`, 300))
	}
	if !strings.Contains(chip, `data-state="crit"`) {
		t.Errorf("chip anchor missing data-state=\"crit\"; anchor: %s", chip)
	}
}

// TestGoldenKeyringChipNotCritWhenAdoptionDisabled is the negative
// of TestGoldenKeyringEmptyEnabled: when adoption is disabled the
// keyring chip must NOT carry the crit state even though keys=0.
func TestGoldenKeyringChipNotCritWhenAdoptionDisabled(t *testing.T) {
	m := newHealthyModel()
	m.AdoptionEnabled = false
	m.Keyring = nil
	html := renderHTMLForGolden(t, m)

	chip := extractTag(html, "<a", `class="chip"`)
	if chip == "" {
		t.Fatalf("could not locate <a class=\"chip\"> anchor")
	}
	if strings.Contains(chip, `data-state="crit"`) {
		t.Errorf("chip anchor unexpectedly carries data-state=\"crit\" when adoption disabled; anchor: %s", chip)
	}
}

// TestNoticeScriptHasNoInnerHTML guards against reintroducing the DOM
// XSS surface that iter-4's codex-review fix removed. The aggregate
// adoption notice mounts its head/body via createElement+textContent;
// any future ".innerHTML=" assignment in the inline script is a
// regression that puts data-outcome strings back on a string-concat
// path. The render-budget check below also catches if someone replaces
// the script wholesale.
func TestNoticeScriptHasNoInnerHTML(t *testing.T) {
	if strings.Contains(statusHTMLRaw, ".innerHTML") {
		t.Errorf("statusHTMLRaw inline JS contains '.innerHTML' — adoption-notice DOM-XSS hardening (codex-review iter-4) regressed; use createElement/textContent")
	}
}

// TestVerdictScriptScopesToVitalCells guards against the verdict-pill JS
// querying bare `[data-state]`, which picked up `#adoptions` table rows
// (`tr[data-state="warn"]` for refused events and `tr[data-state="crit"]` for
// individual failures). That caused a single refused event or sub-threshold
// failure in the ring buffer to flip the top-bar pill to WATCHING/DEGRADED
// next to a server-rendered "All systems nominal" `#verdict-msg`, contradicting
// vitalState("adoptions") (10%/50% thresholds, refusals excluded) and
// verdictExplanation (5 vital cells + keyringCrit).
func TestVerdictScriptScopesToVitalCells(t *testing.T) {
	m := newHealthyModel()
	// 20 events: 18 success, 1 refused, 1 gpg_failed (5% failure rate —
	// below the 10% warn and 50% crit thresholds in vitalState("adoptions")).
	adoptions := make([]adoptionEntry, 0, 20)
	adoptions = append(adoptions,
		adoptionEntry{Host: "a.example.com", SuitePath: "dists/noble", Outcome: "refused", Reason: "upstream_older", CompletedUnixTime: 1_700_006_500, DurationSeconds: 0.1},
		adoptionEntry{Host: "b.example.com", SuitePath: "dists/noble", Outcome: "gpg_failed", Reason: "untrusted_signer", CompletedUnixTime: 1_700_006_400, DurationSeconds: 0.2},
	)
	for i := 0; i < 18; i++ {
		adoptions = append(adoptions, adoptionEntry{Host: "archive.ubuntu.com", SuitePath: "dists/noble", Outcome: "success", CompletedUnixTime: 1_700_006_000 + int64(i), DurationSeconds: 1.0})
	}
	m.RecentAdoptions = adoptions
	html := renderHTMLForGolden(t, m)

	// Server-rendered vitals and explanation stay nominal while the table rows
	// still carry data-state for CSS row striping.
	mustContain(t, html,
		`data-vital="cache" data-state="ok"`,
		`data-vital="suites" data-state="ok"`,
		`data-vital="adoptions" data-state="ok"`,
		`data-vital="gc" data-state="ok"`,
		`data-vital="active" data-state="ok"`,
		`id="verdict-msg">All systems nominal`,
		`<tr data-state="warn" data-outcome="refused"`,
		`<tr data-state="crit" data-outcome="gpg_failed"`,
	)

	// Extract the verdict-pill IIFE and verify it scopes [data-state] strictly
	// to .vital cells (while keeping the explicit .chip keyringCrit check).
	start := strings.Index(html, "document.getElementById('verdict-pill')")
	if start < 0 {
		t.Fatal("rendered HTML missing verdict-pill script")
	}
	endRel := strings.Index(html[start:], "pill.setAttribute('data-state',verdict)")
	if endRel < 0 {
		t.Fatal("rendered HTML missing verdict-pill state update")
	}
	verdictJS := html[start : start+endRel]
	if !strings.Contains(verdictJS, "document.querySelectorAll('.vital[data-state]')") {
		t.Errorf("verdict script must scope state query to .vital[data-state]; got:\n%s", verdictJS)
	}
	if strings.Contains(verdictJS, "querySelectorAll('[data-state]')") {
		t.Errorf("verdict script must not query unscoped [data-state] (matches #adoptions tr rows); got:\n%s", verdictJS)
	}
	if !strings.Contains(verdictJS, "document.querySelector('.chip')") || !strings.Contains(verdictJS, "keyringCrit") {
		t.Errorf("verdict script lost explicit .chip keyringCrit check; got:\n%s", verdictJS)
	}

	// Sub-50% failure rate (2/10 = 20%): ADOPTIONS vital is warn and
	// verdictExplanation says Watching even though individual rows carry
	// data-state="crit".
	warnModel := newHealthyModel()
	warnAdoptions := make([]adoptionEntry, 0, 10)
	for i := 0; i < 2; i++ {
		warnAdoptions = append(warnAdoptions, adoptionEntry{Host: "b.example.com", SuitePath: "dists/noble", Outcome: "gpg_failed", Reason: "untrusted_signer", CompletedUnixTime: 1_700_006_400 + int64(i), DurationSeconds: 0.2})
	}
	for i := 0; i < 8; i++ {
		warnAdoptions = append(warnAdoptions, adoptionEntry{Host: "archive.ubuntu.com", SuitePath: "dists/noble", Outcome: "success", CompletedUnixTime: 1_700_006_000 + int64(i), DurationSeconds: 1.0})
	}
	warnModel.RecentAdoptions = warnAdoptions
	warnHTML := renderHTMLForGolden(t, warnModel)
	mustContain(t, warnHTML,
		`data-vital="adoptions" data-state="warn"`,
		`id="verdict-msg">Watching`,
		`<tr data-state="crit" data-outcome="gpg_failed"`,
	)
}

// TestServerSideEscapesOutcomeMetacharacters ensures html/template
// auto-escapes the data-outcome attribute when an outcome string
// carries HTML metacharacters. Belt-and-suspenders for the notice
// JS's textContent path: if the server-rendered attribute is already
// escaped, even an innerHTML regression would have to first decode
// it to reach an XSS condition.
func TestServerSideEscapesOutcomeMetacharacters(t *testing.T) {
	m := newHealthyModel()
	// Deliberately malicious enum value as a regression probe.
	m.RecentAdoptions = []adoptionEntry{
		{Host: "x", SuitePath: "/", Outcome: `<script>alert(1)</script>`, CompletedUnixTime: 1, DurationSeconds: 1},
	}
	html := renderHTMLForGolden(t, m)
	if strings.Contains(html, `<script>alert(1)</script>`) {
		t.Errorf("html/template did not escape a malicious outcome string; raw script tag appears in output")
	}
	// The escaped form must show up either in the attribute or the
	// badge text. html/template escapes < to &lt; in attribute values.
	if !strings.Contains(html, `&lt;script&gt;`) {
		t.Errorf("expected &lt;script&gt; escaping in rendered HTML; got excerpt: %s", excerpt(html, "alert", 200))
	}
}

func TestGoldenKeyringFull(t *testing.T) {
	m := newHealthyModel() // healthy fixture has 4 bundled + 1 custom
	html := renderHTMLForGolden(t, m)

	// data-source-kind on each row.
	if got := strings.Count(html, `data-source-kind="bundled"`); got < 4 {
		t.Errorf("want at least 4 bundled rows, got %d", got)
	}
	if got := strings.Count(html, `data-source-kind="custom"`); got != 1 {
		t.Errorf("want 1 custom row, got %d", got)
	}
	// Source badge labels.
	mustContain(t, html, `<span class="src src--bundled">BUNDLED</span>`)
	mustContain(t, html, `<span class="src src--custom">CUSTOM</span>`)
	// Fingerprint is chunked into 4-hex groups separated by single
	// space (chunkHex output rendered inside .fp span).
	mustContain(t, html, `<span class="fp">f6ec b376 2474 eda9 d21b 7022 8719 20d1 991b c93c</span>`)
	// Eyebrow counts.
	mustContain(t, html,
		`data-keyring-count="5"`,
		`data-keyring-bundled="4"`,
		`data-keyring-system="0"`,
		`data-keyring-custom="1"`,
	)
}

// TestKeyringUIDDoesNotOverflowSource guards the User-ID-column
// overflow regression observed in 0.9.2 (screenshot adm3.png). The
// original bug combined `.uid {max-width:38ch}` with the nowrap
// inheritance from `<td>{white-space:nowrap}`: the box was capped
// at 38ch but its content couldn't wrap, so names/emails wider
// than 38ch spilled horizontally into the Source column. A first
// fix that allowed `.uid` to wrap misbehaved differently —
// `table-layout:auto` shrunk the only wrappable column when the
// table didn't fit, producing 12-line-tall UID cells next to
// single-line neighbors even though `.table-wrap{overflow-x:auto}`
// could have scrolled. The shipped fix drops max-width entirely
// and lets `.uid` inherit nowrap, so the cell grows to fit
// single-line content and the table-wrap scrolls horizontally
// when needed.
//
// The invariant this test enforces: `.uid` must not bound its
// width unless it ALSO opts back into wrapping. If a future
// contributor re-adds `max-width:` without `white-space:normal`,
// the cell-overflow bug returns immediately.
func TestKeyringUIDDoesNotOverflowSource(t *testing.T) {
	html := renderHTMLForGolden(t, newHealthyModel())

	body := extractCSSRule(t, html, ".uid")
	hasMaxWidth := strings.Contains(body, "max-width:")
	hasWrap := strings.Contains(body, "white-space:normal") ||
		strings.Contains(body, "white-space: normal")
	if hasMaxWidth && !hasWrap {
		t.Errorf(".uid CSS bounds width without allowing wrap; content longer than the cap will overflow into the Source column. rule body: %q", body)
	}

	// Every keyring row must surface the canonical UID via the
	// title attribute so operators can hover-inspect the full
	// `Name (comment) <email>` even when the cell is narrow.
	uidSpans := strings.Count(html, `<span class="uid"`)
	titledSpans := strings.Count(html, `<span class="uid" title=`)
	if uidSpans == 0 {
		t.Fatalf("healthy fixture rendered no .uid spans; keyring template regressed")
	}
	if titledSpans != uidSpans {
		t.Errorf("want every .uid span to carry title=...; got %d titled of %d total", titledSpans, uidSpans)
	}
}

// extractCSSRule returns the body of the first `<selector>{...}`
// rule found in html. Fails the test if the rule is absent.
func extractCSSRule(t *testing.T, html, selector string) string {
	t.Helper()
	needle := selector + "{"
	i := strings.Index(html, needle)
	if i < 0 {
		t.Fatalf("could not find CSS rule %q in rendered HTML", selector)
	}
	start := i + len(needle)
	end := strings.Index(html[start:], "}")
	if end < 0 {
		t.Fatalf("unterminated CSS rule %q in rendered HTML", selector)
	}
	return html[start : start+end]
}

// --- model fixture builders --------------------------------------------------

func newHealthyModel() htmlRenderModel {
	gcLast := int64(1_700_006_800) // 200s before "now" below
	return htmlRenderModel{
		statusModel: statusModel{
			Process: processInfo{
				Version: "v0.test", VCSRevision: "deadbeef", GoVersion: "go-test",
				StartedUnixTime: 1_700_000_000, UptimeSeconds: 7000,
			},
			Cache: cacheInfo{Dir: "/var/cache/apt-cacher-ultra", BytesUsed: 1_073_741_824, BlobCount: 100, URLPathCount: 200, ZeroRefcountBacklog: 5},
			CacheSummary: cacheSummary{ByHost: map[string]cacheSummaryHost{
				"archive.ubuntu.com": {ByArchitecture: map[string]cacheSummaryArchEntry{
					"amd64": {PackageHashCount: 100, BlobCount: 80, BlobBytes: 100_000_000},
				}},
			}},
			RepoCoverage: repoCoverageInfo{
				ArchitecturesSeen:    []string{"amd64"},
				ArchitecturesFilter:  []string{},
				SnapshotsWithSources: 1,
				PackageHashRows:      packageHashRowsInfo{Binary: 100, Total: 100},
			},
			Listeners:       []listenerInfo{{Role: "proxy", Addr: "0.0.0.0:3142"}, {Role: "admin", Addr: "127.0.0.1:6789"}},
			TLSMITM:         &tlsMITMInfo{Enabled: false},
			Suites:          []suiteEntry{{Host: "archive.ubuntu.com", SuitePath: "dists/noble"}},
			GC:              &gcInfo{LastRunUnixTime: &gcLast, LastRunPhase: "periodic", LastRunDurationSeconds: 0.014},
			HotURLPaths:     []hotURLEntry{},
			RecentAdoptions: []adoptionEntry{{Host: "archive.ubuntu.com", SuitePath: "dists/noble", Outcome: "success", CompletedUnixTime: 1_700_006_500, DurationSeconds: 1.2}},
			ActiveHosts:     []activeHostInfo{},
			Keyring: []keyringEntry{
				{PrimaryFingerprint: "F6ECB3762474EDA9D21B7022871920D1991BC93C", PrimaryUID: "Ubuntu Archive Automatic Signing Key", SourcePath: "embedded:ubuntu-archive-keyring.gpg", SubkeyFingerprints: []string{}},
				{PrimaryFingerprint: "790BF87079A2A82B35BB30A28EE45A1CB1BCF1A5", PrimaryUID: "Ubuntu Archive 2012", SourcePath: "embedded:ubuntu-archive-keyring.gpg", SubkeyFingerprints: []string{}},
				{PrimaryFingerprint: "B8B80B5B62256810E725B880AD740365BE388AB1", PrimaryUID: "Debian Archive", SourcePath: "embedded:debian-archive-keyring.gpg", SubkeyFingerprints: []string{}},
				{PrimaryFingerprint: "56F765040B676F631D92A2C5C5CC5FA9DDE20107", PrimaryUID: "Ubuntu ESM apps", SourcePath: "embedded:ubuntu-pro-esm-apps.gpg", SubkeyFingerprints: []string{}},
				{PrimaryFingerprint: "9DC858229FC7DD38854AE5A21CDB76E6E0E9A91E", PrimaryUID: "Docker Release", SourcePath: "/etc/apt/keyrings/docker.gpg", SubkeyFingerprints: []string{}},
			},
		},
		AdoptionEnabled:   true,
		GCIntervalSeconds: 3600,
	}
}

func newWarmingUpModel() htmlRenderModel {
	return htmlRenderModel{
		statusModel: statusModel{
			Process:         processInfo{Version: "v0.test", VCSRevision: "deadbeef", GoVersion: "go-test", StartedUnixTime: 1_700_000_000, UptimeSeconds: 60},
			Cache:           cacheInfo{Dir: "/var/cache/apt-cacher-ultra"},
			CacheSummary:    cacheSummary{ByHost: map[string]cacheSummaryHost{}},
			RepoCoverage:    repoCoverageInfo{ArchitecturesSeen: []string{}, ArchitecturesFilter: []string{}},
			Listeners:       []listenerInfo{{Role: "admin", Addr: "127.0.0.1:6789"}},
			TLSMITM:         &tlsMITMInfo{Enabled: false},
			Suites:          []suiteEntry{},
			GC:              &gcInfo{}, // LastRunUnixTime nil → "NO GC RUN YET"
			HotURLPaths:     []hotURLEntry{},
			RecentAdoptions: []adoptionEntry{},
			ActiveHosts:     []activeHostInfo{},
			Keyring:         []keyringEntry{},
		},
		AdoptionEnabled:   true, // adoption enabled but no keys yet — will trip keyring crit
		GCIntervalSeconds: 3600,
	}
}

func newWatchingLaggingModel(nLag int) htmlRenderModel {
	m := newHealthyModel()
	m.Suites = make([]suiteEntry, 0, nLag+1)
	for i := 0; i < nLag; i++ {
		seenAt := int64(1_700_005_000)
		successAt := int64(1_700_001_000) // ~1h ago — under 24h, so warn not crit
		m.Suites = append(m.Suites, suiteEntry{
			Host:                          fmt.Sprintf("host%d.example.com", i),
			SuitePath:                     "dists/noble",
			LastSuccessUnixTime:           &successAt,
			InReleaseChangeSeenAtUnixTime: &seenAt,
			Lagging:                       "(lagging 1h 6m)",
			LagSeconds:                    3960,
			LagWarn:                       true,
		})
	}
	// Add one healthy suite so the panel still has a non-warn baseline.
	m.Suites = append(m.Suites, suiteEntry{Host: "archive.ubuntu.com", SuitePath: "dists/noble"})
	return m
}

func newDegradedGPGModel() htmlRenderModel {
	m := newHealthyModel()
	// 6 fail / 4 success = 60% non-success → crit
	m.RecentAdoptions = make([]adoptionEntry, 10)
	for i := 0; i < 6; i++ {
		m.RecentAdoptions[i] = adoptionEntry{Host: "download.docker.com", SuitePath: "dists/noble", Outcome: "gpg_failed", Reason: "untrusted_signer", CompletedUnixTime: 1_700_006_000 + int64(i)*10, DurationSeconds: 0.4}
	}
	for i := 6; i < 10; i++ {
		m.RecentAdoptions[i] = adoptionEntry{Host: "archive.ubuntu.com", SuitePath: "dists/noble", Outcome: "success", CompletedUnixTime: 1_700_005_500 + int64(i)*10, DurationSeconds: 1.1}
	}
	return m
}

// TestGoldenAcceptAnySignerChipRendered asserts the keyring section
// surfaces the "Trust: accept any signer" chip and exposes the
// data-accept-any-signer="true" attribute that the inline JS reads to
// adjust the gpg_failed hint text. Inert when the flag is off (default
// fixtures don't set it).
func TestGoldenAcceptAnySignerChipRendered(t *testing.T) {
	m := newHealthyModel()
	m.AcceptAnySigner = true
	html := renderHTMLForGolden(t, m)

	mustContain(t, html,
		`data-accept-any-signer="true"`,
		`Trust: accept any signer`,
		// Hint text branch in the inline JS is selected via that data
		// attribute. The substring is present in the JS source verbatim.
		`gpg_failed typically indicates a structural decode failure`,
	)
}

// TestGoldenAcceptAnySignerChipAbsentByDefault asserts the chip is
// absent when the flag is off and the JS hint takes the original
// branch.
func TestGoldenAcceptAnySignerChipAbsentByDefault(t *testing.T) {
	m := newHealthyModel()
	// AcceptAnySigner intentionally left zero.
	html := renderHTMLForGolden(t, m)

	mustContain(t, html, `data-accept-any-signer="false"`)
	mustNotContain(t, html, `Trust: accept any signer`)
}

// TestGoldenKeyringEmptyEnabled_AcceptAnySignerSuppressesCrit asserts
// that with accept_any_signer = true, an empty keyring under enabled
// adoption is NOT a critical state: the chip drops the crit data
// attribute, the empty block uses the non-crit class, and the message
// frames the empty keyring as workable rather than broken.
func TestGoldenKeyringEmptyEnabled_AcceptAnySignerSuppressesCrit(t *testing.T) {
	m := newHealthyModel()
	m.AdoptionEnabled = true
	m.Keyring = nil
	m.AcceptAnySigner = true
	html := renderHTMLForGolden(t, m)

	mustContain(t, html,
		`data-adoption-enabled="true"`,
		`data-accept-any-signer="true"`,
		// Non-crit empty block — note absence of empty--crit modifier.
		`<div class="empty"><div class="empty__head">NO GPG KEYS LOADED`,
		// Body text mentions the relaxation context so the operator
		// understands the empty keyring is intentional.
		"accept_any_signer = true",
		"Apt clients on the fleet remain the authoritative trust anchor",
	)
	mustNotContain(t, html, `empty empty--crit`)

	chip := extractTag(html, "<a", `class="chip"`)
	if chip == "" {
		t.Fatalf("could not locate <a class=\"chip\"> anchor")
	}
	if strings.Contains(chip, `data-state="crit"`) {
		t.Errorf("chip anchor should not carry data-state=\"crit\" under accept_any_signer; anchor: %s", chip)
	}
}

// --- helpers ----------------------------------------------------------------

func mustContain(t *testing.T, html string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if !strings.Contains(html, n) {
			t.Errorf("rendered HTML missing %q\nexcerpt around: %s", n, excerptAround(html, n, 200))
		}
	}
}

func mustNotContain(t *testing.T, html string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if strings.Contains(html, n) {
			t.Errorf("rendered HTML unexpectedly contains %q\nexcerpt: %s", n, excerptAround(html, n, 200))
		}
	}
}

func excerpt(html, marker string, n int) string {
	i := strings.Index(html, marker)
	if i == -1 {
		return "(marker not present)"
	}
	end := i + n
	if end > len(html) {
		end = len(html)
	}
	return html[i:end]
}

// extractTag returns the first occurrence of the opening tag whose
// raw text starts with tagStart (e.g. "<a") AND contains the
// classMarker substring (e.g. `class="chip"`), up to the
// closing `>`. Used to scope attribute assertions to a specific
// element rather than the whole document — important because the
// inline <style> block references the same data-state values as the
// element attributes and a blanket strings.Contains check would
// falsely pass on CSS-only text.
func extractTag(html, tagStart, classMarker string) string {
	i := 0
	for {
		j := strings.Index(html[i:], tagStart)
		if j == -1 {
			return ""
		}
		j += i
		end := strings.Index(html[j:], ">")
		if end == -1 {
			return ""
		}
		tag := html[j : j+end+1]
		if strings.Contains(tag, classMarker) {
			return tag
		}
		i = j + 1
	}
}

func excerptAround(html, needle string, n int) string {
	if needle == "" {
		return ""
	}
	for try := len(needle); try > 1; try-- {
		i := strings.Index(html, needle[:try])
		if i == -1 {
			continue
		}
		start := max(0, i-n/2)
		end := i + try + n/2
		if end > len(html) {
			end = len(html)
		}
		return fmt.Sprintf("…%s…", html[start:end])
	}
	return "(no overlap with rendered HTML)"
}
