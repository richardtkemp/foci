package all_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"foci/internal/delegator"
	_ "foci/internal/delegator/all"
	"foci/internal/modelcaps"
)

// repoRoot is the module root, relative to this package's directory (the
// working directory of its tests).
const repoRoot = "../../.."

func TestSpecs_RegisteredAndValid(t *testing.T) {
	specs := delegator.Specs()
	var names []string
	for _, s := range specs {
		names = append(names, s.Name)
		if err := s.Validate(); err != nil {
			t.Errorf("invalid Spec:\n%v", err)
		}
	}
	if want := "claude-code,codex,opencode"; strings.Join(names, ",") != want {
		t.Errorf("registered backends = %v, want %s", names, want)
	}
}

// proofs names, for every backend, the test that proves each KindBehaviour
// capability it declares Yes or Partial (#2154 Q4; Partial: the part it
// claims). A behavioural claim has no method to
// check, so without a named proof nothing stops a backend claiming what it
// never does (cctmux claimed nudges and streaming it never delivered). The
// test must exist in the backend's own package.
var proofs = map[string]map[delegator.Capability]string{
	"claude-code": {
		delegator.CapPostToolNudge:            "TestHandleHookResponse_PostToolNudgeDispatched",
		delegator.CapPreAnswerNudge:           "TestOnResult_PreAnswerReDispatches",
		delegator.CapStreaming:                "TestOnStreamEvent_TextDelta",
		delegator.CapControlModel:             "TestSendControl_SetModel",
		delegator.CapControlEffort:            "TestSendControl_ApplyFlagSettings",
		delegator.CapControlPermissionMode:    "TestSendControl_SetPermissionMode",
		delegator.CapUnstartedReadinessProbe:  "TestCheckReady_Authenticated",
		delegator.CapPreToolRules:             "TestBuildHookSettingsJSON_PreToolRules",
		delegator.CapStopRules:                "TestBuildHookSettingsJSON_StopRules",
		delegator.CapRelogin:                  "TestCheckReady_NotAuthenticated_TriggersRelogin",
		delegator.CapPermissionRules:          "TestRespondToPermissionWithRule",
		delegator.CapCommandApprovalAllowlist: "TestHandlePermissionRequest_AutoApprove",
		delegator.CapIsolatedBatch:            "TestStart_AccessLaunchArgs",
		delegator.CapReadOnlyBatch:            "TestStart_AccessLaunchArgs",
		delegator.CapLimitReset:               "TestParseUsagePayload_UsageAvailability",
		delegator.CapMidTurnSteer:             "TestInject_Steer_InFlight_NoInterrupt_PriorityNext",
		delegator.CapToolIO:                   "TestToolIO_InputsAndOutputsReachSessionEvents",
	},
	"codex": {
		delegator.CapEphemeralSessions:        "TestEphemeralForkAdoptsLiveThread",
		delegator.CapStreaming:                "TestDispatch_StreamingDeltas",
		delegator.CapControlModel:             "TestSendControl_SetModel",
		delegator.CapControlEffort:            "TestSendControl_Effort",
		delegator.CapControlPermissionMode:    "TestSendControl_SetPermissionMode",
		delegator.CapUnstartedReadinessProbe:  "TestCheckReady_BinaryInPath",
		delegator.CapCommandApprovalAllowlist: "TestOnCommandApproval_AutoApproveRuleAccepts",
		delegator.CapReadOnlyBatch:            "TestStartThread_ReadOnlyBatchSandbox",
		delegator.CapMidTurnSteer:             "TestImmediateInject_InFlight_SteerAndUserFold",
		delegator.CapToolIO:                   "TestToolIO_InputsAndOutputsReachSessionEvents",
		delegator.CapLimitReset:               "TestQueryUsage_UsageAvailability",
		delegator.CapPreToolRules:             "TestLaunch_PassesPreToolRulesToHookEnv",
	},
	"opencode": {
		delegator.CapPreAnswerNudge:           "TestOnSessionIdle_PreAnswerReDispatches",
		delegator.CapStreaming:                "TestOnMessagePartDelta_TextFiresOnTextDelta",
		delegator.CapControlModel:             "TestSendControl_SetModel",
		delegator.CapControlPermissionMode:    "TestSendControl_SetPermissionMode",
		delegator.CapCommandApprovalAllowlist: "TestAutoApprove_BashMatchingRule_NoPrompt",
		delegator.CapReadOnlyBatch:            "TestBackend_Start_ReadOnlyBatch_RulesetEnforced",
		delegator.CapToolIO:                   "TestToolIO_InputsAndOutputsReachSessionEvents",
	},
}

func TestBehaviourCapabilities_HaveProofs(t *testing.T) {
	for _, s := range delegator.Specs() {
		dir := packageDir(t, s)
		tests := testFuncs(t, dir)
		named := proofs[s.Name]
		for _, c := range delegator.AllCapabilities() {
			if c.Info().Kind != delegator.KindBehaviour {
				if _, ok := named[c]; ok {
					t.Errorf("%s: proof for %s, which is not a behavioural capability", s.Name, c)
				}
				continue
			}
			proof, ok := named[c]
			claims := s.Supports(c) || s.Support(c).State() == delegator.PartialState
			switch {
			case claims && !ok:
				t.Errorf("%s declares %s Yes or Partial with no proving test: add one to proofs in %s", s.Name, c, "internal/delegator/all/spec_test.go")
			case !claims && ok:
				t.Errorf("%s: stale proof %s for %s, which it does not declare Yes or Partial", s.Name, proof, c)
			case ok && !tests[proof]:
				t.Errorf("%s: proof %s for %s is not a test in %s", s.Name, proof, c, dir)
			}
		}
	}
}

// packageDir is the source directory of the backend's package, from its
// Prototype's type.
func packageDir(t *testing.T, s delegator.Spec) string {
	t.Helper()
	pkg := reflect.TypeOf(s.Prototype).Elem().PkgPath()
	rel, ok := strings.CutPrefix(pkg, "foci/")
	if !ok {
		t.Fatalf("%s: prototype package %q is outside the module", s.Name, pkg)
	}
	return filepath.Join(repoRoot, rel)
}

func testFuncs(t *testing.T, dir string) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no test files in %s (err %v)", dir, err)
	}
	out := map[string]bool{}
	fset := token.NewFileSet()
	for _, f := range files {
		af, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, d := range af.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && strings.HasPrefix(fd.Name.Name, "Test") {
				out[fd.Name.Name] = true
			}
		}
	}
	return out
}

// TestSpecs_NudgesAndStreaming pins each backend's declared nudge and
// streaming capabilities to what it implements (#2154).
func TestSpecs_NudgesAndStreaming(t *testing.T) {
	type caps struct{ postTool, preAnswer, streaming bool }
	want := map[string]caps{
		"claude-code": {true, true, true},
		"opencode":    {false, true, true},
		"codex":       {false, false, true},
	}
	for name, w := range want {
		s, ok := delegator.SpecFor(name)
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		got := caps{s.Supports(delegator.CapPostToolNudge), s.Supports(delegator.CapPreAnswerNudge), s.Supports(delegator.CapStreaming)}
		if got != w {
			t.Errorf("%s: (post_tool, pre_answer, streaming) = %+v, want %+v", name, got, w)
		}
	}
}

// TestSpecs_LiveModel pins each backend's live_model declaration to the
// #2252 contract: claude-code (CC's system/init carries the resolved id) and
// codex (the thread start response, #2879) can name their running model before
// a turn result; opencode surfaces a model only at session idle, so it declares
// No and delegator.As[LiveModelReporter] must refuse it.
func TestSpecs_LiveModel(t *testing.T) {
	want := map[string]bool{"claude-code": true, "codex": true, "opencode": false}
	for name, w := range want {
		s, ok := delegator.SpecFor(name)
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		if got := s.Supports(delegator.CapLiveModel); got != w {
			t.Errorf("%s: live_model = %v, want %v", name, got, w)
		}
	}
}

// TestSpecs_ToolIO pins each backend's tool_io declaration (#3187 Q127): no
// delegated backend reports every tool's input and output today, and each
// says what it leaves out.
func TestSpecs_ToolIO(t *testing.T) {
	for _, name := range []string{"claude-code", "codex", "opencode"} {
		s, ok := delegator.SpecFor(name)
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		if sup := s.Support(delegator.CapToolIO); sup.State() != delegator.PartialState || sup.Reason == "" {
			t.Errorf("%s: tool_io = %+v, want Partial with a reason", name, sup)
		}
	}
}

// TestSpecs_ModelcapsKey holds modelcaps.BackendKey to each Spec.
func TestSpecs_ModelcapsKey(t *testing.T) {
	for _, s := range delegator.Specs() {
		if got := modelcaps.BackendKey(s.Name); got != s.ModelcapsKey {
			t.Errorf("%s: modelcaps.BackendKey = %q, Spec.ModelcapsKey = %q", s.Name, got, s.ModelcapsKey)
		}
	}
}

func TestHumanReadableBackendName(t *testing.T) {
	for backend, want := range map[string]string{
		"claude-code": "Claude Code",
		"codex":       "Codex CLI",
		"opencode":    "OpenCode",
	} {
		if got := delegator.HumanReadableBackendName(backend); got != want {
			t.Errorf("HumanReadableBackendName(%q) = %q, want %q", backend, got, want)
		}
	}
}

const (
	docBegin = "<!-- BEGIN GENERATED CAPABILITIES: internal/delegator/all TestBackendsDoc_CapabilityTable. Edit the Specs, not this block. -->"
	docEnd   = "<!-- END GENERATED CAPABILITIES -->"
)

// TestBackendsDoc_CapabilityTable keeps the capability table in
// docs/BACKENDS.md equal to what the Specs declare, so the docs cannot drift.
// On a mismatch it prints the block to paste between the markers.
func TestBackendsDoc_CapabilityTable(t *testing.T) {
	path := filepath.Join(repoRoot, "docs", "BACKENDS.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	i, j := strings.Index(doc, docBegin), strings.Index(doc, docEnd)
	if i < 0 || j < i {
		t.Fatalf("%s: generated-capabilities markers missing; add:\n%s\n%s%s", path, docBegin, renderCapabilityTable(delegator.Specs()), docEnd)
	}
	got := doc[i+len(docBegin) : j]
	want := renderCapabilityTable(delegator.Specs())
	if got != want {
		t.Errorf("%s capability table is stale; replace the block between the markers with:\n%s", path, want)
	}
}

func renderCapabilityTable(specs []delegator.Spec) string {
	var b strings.Builder
	b.WriteString("\n| Capability | Meaning |")
	sep := "\n|---|---|"
	for _, s := range specs {
		b.WriteString(" " + s.Name + " |")
		sep += "---|"
	}
	b.WriteString(sep + "\n")
	why := map[delegator.Capability][]string{}
	for _, c := range delegator.AllCapabilities() {
		info := c.Info()
		b.WriteString("| `" + info.Name + "` | " + escapeCell(info.Doc) + " |")
		for _, s := range specs {
			sup := s.Support(c)
			switch sup.State() {
			case delegator.Supported:
				b.WriteString(" ✓ |")
			case delegator.Unsupported:
				b.WriteString(" ✗ |")
				why[c] = append(why[c], s.Name+": "+sup.Reason)
			case delegator.NotApplicableState:
				b.WriteString(" n/a |")
				why[c] = append(why[c], s.Name+" (n/a): "+sup.Reason)
			case delegator.PartialState:
				b.WriteString(" partial |")
				why[c] = append(why[c], s.Name+" (partial): "+sup.Reason)
			default:
				b.WriteString(" ? |")
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("\nWhy not:\n\n")
	caps := make([]delegator.Capability, 0, len(why))
	for c := range why {
		caps = append(caps, c)
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i] < caps[j] })
	for _, c := range caps {
		b.WriteString("- `" + c.String() + "`: " + strings.Join(why[c], "; ") + ".\n")
	}
	b.WriteString("\n")
	return b.String()
}

func escapeCell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }

// TestUsageBackends_ProvideUsageReports is #3103 requirement 8 (H9): every
// registered backend with a usage query (claude-code, codex) declares
// usage_reports and implements UsageReporter; one without (opencode) is not
// required to.
func TestUsageBackends_ProvideUsageReports(t *testing.T) {
	iface := reflect.TypeFor[delegator.UsageReporter]()
	var usage []string
	for _, s := range delegator.Specs() {
		if !s.Supports(delegator.CapUsageQuery) {
			continue
		}
		usage = append(usage, s.Name)
		if !s.Supports(delegator.CapUsageReports) {
			t.Errorf("%s has a usage query but does not declare usage_reports", s.Name)
		}
		if !reflect.TypeOf(s.Prototype).Implements(iface) {
			t.Errorf("%s has a usage query but does not implement UsageReporter", s.Name)
		}
	}
	if got := strings.Join(usage, ","); got != "claude-code,codex" {
		t.Errorf("backends with a usage query = %s, want claude-code,codex", got)
	}
}
