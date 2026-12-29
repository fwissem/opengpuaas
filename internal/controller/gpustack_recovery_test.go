package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Failure and recovery scenarios of the GPU stack switch (owner decision
// W22-F13-INTEGRATION-01, section 10), on the fake API of
// gpustack_switch_test.go: MIG Manager slow, down, busy or failed, a node
// reboot, a pool's inventory missing, a recovery interrupted.

// TestSwitchGPUStacksMIGWriteWaitsWhileBusy (section 10: a stale success
// must not advance a transition): a write of nvidia.com/mig.config while MIG
// Manager is still applying an earlier one (state pending) would take the
// success of that earlier one for the answer to its own. The switch waits
// until MIG Manager has settled, then writes.
func TestSwitchGPUStacksMIGWriteWaitsWhileBusy(t *testing.T) {
	t.Run("back while MIG Manager still applies the way out", func(t *testing.T) {
		r := migOffWritten(t)
		r.label(v1alpha1.LabelMIGConfigState, "pending")
		r.pass()
		// The administrator brings the node back before MIG Manager is done.
		r.back(v1alpha1.GPUStackMIGOff)
		r.pass()
		r.pass() // MIG Manager still busy with all-disabled
		// MIG Manager ends the earlier write: all-disabled, not the saved layout.
		r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
		s, _ := r.pass()
		if r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole || s.step != v1alpha1.GPUStackMIGRestore {
			t.Fatalf("the DRA plugin came back on the success of the earlier write: state %+v, labels %v", s, r.labels())
		}
		// Now settled: the saved layout is written, and only MIG Manager's
		// answer to it brings the DRA plugin back.
		if r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
			t.Fatalf("the saved layout was not written once MIG Manager settled: %v", r.labels())
		}
		r.pass()
		if r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
			t.Fatalf("the DRA plugin came back before MIG Manager answered the restore: %v", r.labels())
		}
		r.label(v1alpha1.LabelMIGConfigState, "pending")
		r.pass()
		r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
		if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOn || r.labels()[v1alpha1.LabelGPUStack] != "" {
			t.Errorf("MIG Manager answered the restore: state %+v, labels %v", s, r.labels())
		}
	})
	t.Run("out while MIG Manager applies an earlier layout", func(t *testing.T) {
		// The administrator changed the layout just before taking the node out.
		r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb",
			v1alpha1.LabelMIGConfigState: "pending", v1alpha1.LabelDevicePlugin: "false"})
		r.leave()
		r.pass()
		r.pass()
		r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess) // all-3g.40gb applied
		r.pass()
		if r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
			t.Fatalf("the device plugin turned on on the success of the earlier layout: %v", r.labels())
		}
		if r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled ||
			r.api.nodes[stackTestNode].Annotations[v1alpha1.AnnotationSavedMIGConfig] != "all-3g.40gb" {
			t.Fatalf("MIG off not written once MIG Manager settled: labels %v, annotations %v", r.labels(), r.api.nodes[stackTestNode].Annotations)
		}
		r.label(v1alpha1.LabelMIGConfigState, "pending")
		r.pass()
		r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
		if s, _ := r.pass(); s.step != v1alpha1.GPUStackDevicePluginOn || r.labels()[v1alpha1.LabelDevicePlugin] != "true" {
			t.Errorf("MIG Manager answered MIG off: state %+v, labels %v", s, r.labels())
		}
	})
	t.Run("back while MIG Manager reboots the node", func(t *testing.T) {
		r := migOffWritten(t)
		r.label(v1alpha1.LabelMIGConfigState, "rebooting")
		r.pass()
		r.back(v1alpha1.GPUStackMIGOff)
		for range 2 {
			if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore || r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
				t.Fatalf("restore written while rebooting: state %+v, labels %v", s, r.labels())
			}
		}
		r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
		if r.pass(); r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" || r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
			t.Errorf("settled: labels %v", r.labels())
		}
	})
	t.Run("removal of an empty saved layout while MIG Manager is busy", func(t *testing.T) {
		r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
			v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: "pending",
			v1alpha1.LabelDevicePlugin: "false"})
		r.annotate(v1alpha1.AnnotationSavedMIGConfig, "")
		r.back(v1alpha1.GPUStackMIGOff)
		for range 2 {
			if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore || r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled ||
				!strings.Contains(s.message, "waits until MIG Manager") {
				t.Fatalf("layout removed while pending: state %+v, labels %v", s, r.labels())
			}
		}
		r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
		r.pass()
		if _, ok := r.labels()[v1alpha1.LabelMIGConfig]; ok {
			t.Fatalf("settled: the layout was not removed: %v", r.labels())
		}
		if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOn || r.labels()[v1alpha1.LabelGPUStack] != "" {
			t.Errorf("after the removal: state %+v, labels %v", s, r.labels())
		}
	})
}

// TestSwitchGPUStacksBackBeforeMIGManagerReacts (security review SH,
// finding 1): the node comes back right after the way out wrote
// all-disabled, before MIG Manager posts pending. The restore waits for MIG
// Manager's answer to that write, so all-disabled's success is never taken
// for the restore's.
func TestSwitchGPUStacksBackBeforeMIGManagerReacts(t *testing.T) {
	r := migOffWritten(t)
	r.back(v1alpha1.GPUStackMIGOff)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore || r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Fatalf("restore written before MIG Manager answered the way out: state %+v, labels %v", s, r.labels())
	}
	r.label(v1alpha1.LabelMIGConfigState, "pending") // MIG Manager on all-disabled
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	r.pass()
	if r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole || r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
		t.Fatalf("all-disabled's success: labels %v, want the restore written and the DRA plugin still off", r.labels())
	}
	r.pass()
	if r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		t.Fatalf("the DRA plugin came back before MIG Manager answered the restore: %v", r.labels())
	}
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOn || r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Errorf("MIG Manager answered the restore: state %+v, labels %v", s, r.labels())
	}
}

// TestSwitchGPUStacksBackAfterMissedPending (code review RH, L2): MIG
// Manager answered the way out with a pending the switch never saw, or is
// down; the labels cannot tell. The restore waits for that answer at most
// migSettle, then is written: the node is not held for ever, and the
// restore's own answer still brings the DRA plugin back.
func TestSwitchGPUStacksBackAfterMissedPending(t *testing.T) {
	r := migOffWritten(t)
	start := r.clock
	r.clock = start.Add(30 * time.Second)
	r.back(v1alpha1.GPUStackMIGOff)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore || r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled ||
		!strings.Contains(s.message, "waits until MIG Manager") {
		t.Fatalf("30 s after the way out: state %+v, labels %v", s, r.labels())
	}
	r.clock = start.Add(migSettle)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore || r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
		t.Fatalf("held past migSettle: state %+v, labels %v", s, r.labels())
	}
	r.pass()
	if r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		t.Fatalf("the DRA plugin came back on the old success: %v", r.labels())
	}
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOn || r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Errorf("MIG Manager answered the restore: state %+v, labels %v", s, r.labels())
	}
}

// TestSwitchGPUStacksRestoreUnanswered (section 10: old success still
// visible, MIG Manager slow or down, on the way back): the success left by
// the way out is never taken as the answer to the restore; past migSettle
// the entry says MIG Manager has not answered, once; the DRA plugin comes
// back only after MIG Manager passed through another state.
func TestSwitchGPUStacksRestoreUnanswered(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "false"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.back(v1alpha1.GPUStackWholeCards)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore || r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
		t.Fatalf("restore: state %+v, labels %v", s, r.labels())
	}
	for _, after := range []time.Duration{time.Second, migSettle, 10 * migSettle} {
		r.clock = r.clock.Add(after)
		s, _ := r.pass()
		if r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole || s.step != v1alpha1.GPUStackMIGRestore || !s.back {
			t.Fatalf("%s after the restore: the DRA plugin came back on the old success: state %+v, labels %v", after, s, r.labels())
		}
		if unanswered := strings.Contains(s.message, "MIG Manager has not answered"); unanswered != (after >= migSettle) {
			t.Errorf("%s after the restore: message %q", after, s.message)
		}
	}
	if w := r.warnings(); len(w) != 1 || !strings.Contains(w[0], "has not answered") {
		t.Errorf("warnings %q, want one that MIG Manager has not answered", w)
	}
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore || s.message != "" || r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		t.Errorf("pending: state %+v, labels %v", s, r.labels())
	}
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOn || r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Errorf("MIG Manager answered: state %+v, labels %v", s, r.labels())
	}
}

// TestSwitchGPUStacksMIGFailedRecovery (section 10: MIG Manager failure,
// restoration failure, interrupted recovery): a failed MIG Manager stops
// either way with the problem in the entry and one Warning each time; the
// administrator can bring the node back; taken out again half way back it is
// held, and the saved layout survives every turn.
func TestSwitchGPUStacksMIGFailedRecovery(t *testing.T) {
	r := migOffWritten(t)
	failed := func(step v1alpha1.GPUStackStep, back bool) {
		t.Helper()
		r.label(v1alpha1.LabelMIGConfigState, "pending")
		r.pass()
		r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateFailed)
		for range 2 {
			s, _ := r.pass()
			if s.step != step || s.back != back || !strings.Contains(s.message, "MIG Manager failed") {
				t.Fatalf("MIG Manager failed at %s: state %+v", step, s)
			}
			r.clock = r.clock.Add(time.Hour)
		}
		if w := r.warnings(); len(w) != 1 || !strings.Contains(w[0], "MIG Manager failed") {
			t.Errorf("at %s: warnings %q, want one that MIG Manager failed", step, w)
		}
		if r.api.nodes[stackTestNode].Annotations[v1alpha1.AnnotationSavedMIGConfig] != "all-3g.40gb" {
			t.Fatalf("at %s: the saved layout changed: %v", step, r.api.nodes[stackTestNode].Annotations)
		}
	}
	// Out: MIG Manager fails to disable MIG; the device plugin stays off.
	failed(v1alpha1.GPUStackMIGOff, false)
	if r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Fatalf("the device plugin turned on after MIG Manager failed: %v", r.labels())
	}
	// Recovery: the administrator brings the node back; the saved layout is
	// written although the state still says failed.
	r.back(v1alpha1.GPUStackMIGOff)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore || r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
		t.Fatalf("back after a failure: state %+v, labels %v", s, r.labels())
	}
	// The restore fails too: the DRA plugin stays off.
	failed(v1alpha1.GPUStackMIGRestore, true)
	if r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		t.Fatalf("the DRA plugin came back after the restore failed: %v", r.labels())
	}
	// Interrupted: the administrator takes the node out again while the DRA
	// plugin is away: held, nothing written.
	r.outside(v1alpha1.NodePhaseUnmanaged)
	writes := r.writes()
	if s, _ := r.pass(); !strings.Contains(s.message, "then take it out again") || r.writes() != writes {
		t.Fatalf("out again half way back: state %+v, writes %v", s, r.api.bodies[writes:])
	}
	r.warnings()
	// Back once more: MIG Manager answers, the way back ends, and the node
	// can go out again.
	r.back(v1alpha1.GPUStackMIGRestore)
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	r.pass()
	r.plugin = stackPlugin("dra-plugin", "ds-1")
	r.slices(true, "mig")
	r.pass()
	if saved, ok := r.saved(); ok || r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Fatalf("the way back did not end: labels %v, saved layout %q", r.labels(), saved)
	}
	r.outside(v1alpha1.NodePhaseUnmanaged)
	r.leave()
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGOff || r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("out after the whole way back: state %+v, labels %v", s, r.labels())
	}
}

// TestSwitchGPUStacksNodeReboot (section 10: node reboot during a
// transition): MIG Manager rebooting the node to disable MIG, then the node
// rebooting at whole cards (no GPU advertised for a while, MIG Manager
// applying the layout again): nothing is written meanwhile, no Warning, and
// the switch goes on, or comes back to whole cards, from what it reads.
func TestSwitchGPUStacksNodeReboot(t *testing.T) {
	r := migOffWritten(t)
	r.label(v1alpha1.LabelMIGConfigState, "rebooting")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGOff || r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Fatalf("rebooting: state %+v, labels %v", s, r.labels())
	}
	r.label(v1alpha1.LabelMIGConfigState, "pending") // MIG Manager at boot
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDevicePluginOn || r.labels()[v1alpha1.LabelDevicePlugin] != "true" {
		t.Fatalf("after the reboot: state %+v, labels %v", s, r.labels())
	}
	r.gpus("nvidia.com/gpu")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackWholeCards {
		t.Fatalf("whole cards: state %+v", s)
	}
	// A reboot at whole cards.
	writes := r.writes()
	r.gpus()
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGOff {
		t.Errorf("rebooted, MIG Manager at boot: state %+v", s)
	}
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDevicePluginOn {
		t.Errorf("rebooted, no GPU advertised yet: state %+v", s)
	}
	r.gpus("nvidia.com/gpu")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackWholeCards || s.message != "" {
		t.Errorf("rebooted, GPUs back: state %+v", s)
	}
	if r.writes() != writes {
		t.Errorf("the switch wrote during the reboot: %v", r.api.bodies[writes:])
	}
	if w := r.warnings(); len(w) != 0 {
		t.Errorf("warnings %q, want none", w)
	}
}

// TestSwitchGPUStacksWaitBoundObservable (section 10: failure remains
// observable): a wait that never ends with no failure state of its own (no
// GPU advertised after a reboot; an empty slice after the way back, E59)
// says so in the entry with what to check, and one Warning, once past its
// bound; nothing is written, and the switch goes on once the wait ends.
func TestSwitchGPUStacksWaitBoundObservable(t *testing.T) {
	t.Run("out: no GPU advertised", func(t *testing.T) {
		r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
			v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
			v1alpha1.LabelDevicePlugin: "true"})
		r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
		for _, after := range []time.Duration{0, 11 * time.Minute, time.Hour} {
			r.clock = r.clock.Add(after)
			s, _ := r.pass()
			if over := strings.Contains(s.message, "has waited more than") && strings.Contains(s.message, "advertises no nvidia.com/gpu"); s.step != v1alpha1.GPUStackDevicePluginOn || over != (after > 0) {
				t.Errorf("%s later: state %+v", after, s)
			}
		}
		if w := r.warnings(); len(w) != 1 || r.writes() != 0 {
			t.Errorf("warnings %q, writes %v; want one warning and no write", w, r.api.bodies)
		}
		r.gpus("nvidia.com/gpu")
		if s, _ := r.pass(); s.step != v1alpha1.GPUStackWholeCards || s.message != "" {
			t.Errorf("GPUs advertised: state %+v", s)
		}
	})
	t.Run("back: an empty slice", func(t *testing.T) {
		r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb",
			v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess, v1alpha1.LabelDevicePlugin: "false"})
		r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
		r.back(v1alpha1.GPUStackDRAPluginOn)
		r.slices(true)
		r.pass()
		r.wait(migSettle)
		for _, after := range []time.Duration{0, 16 * time.Minute, time.Hour} {
			r.clock = r.clock.Add(after)
			s, _ := r.pass()
			if over := strings.Contains(s.message, "has waited more than") && strings.Contains(s.message, "kubelet plugin pod"); s.step != v1alpha1.GPUStackDRAPluginOn || !s.back || over != (after > 0) {
				t.Errorf("%s later: state %+v", after, s)
			}
		}
		if w := r.warnings(); len(w) != 1 || r.writes() != 0 {
			t.Errorf("warnings %q, writes %v; want one warning and no write", w, r.api.bodies)
		}
		r.slices(true, "mig")
		r.pass()
		if _, ok := r.api.nodes[stackTestNode].Annotations[v1alpha1.AnnotationSavedMIGConfig]; ok {
			t.Errorf("MIG devices published: the saved layout stayed: %v", r.api.nodes[stackTestNode].Annotations)
		}
	})
}

// TestSwitchGPUStacksMissingInventoryKeepsStep (section 10: device inventory
// missing for a while; E13): a pool listing the node without an inventory
// keeps the node's published step and message and writes nothing; once the
// inventory is back the switch goes on.
func TestSwitchGPUStacksMissingInventoryKeepsStep(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb",
		v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess, v1alpha1.LabelDevicePlugin: "false"})
	r.leave()
	writes := r.writes()
	r.stored = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": {{Node: stackTestNode, Phase: v1alpha1.NodePhaseUnmanaged,
		GPUStack: v1alpha1.GPUStackDRAPluginOff, GPUStackMessage: "a message"}}}
	inv := r.invs["pool-a"]
	r.invs["pool-a"] = nil
	if s, ok := r.pass(); !ok || s.step != v1alpha1.GPUStackDRAPluginOff || s.message != "a message" || r.writes() != writes {
		t.Errorf("inventory missing: state %+v, %v, writes %v; want the published step kept", s, ok, r.api.bodies)
	}
	r.invs["pool-a"] = inv
	r.pass()
	if s := r.wait(pluginSettle); s.step != v1alpha1.GPUStackMIGOff || r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("inventory back: state %+v, labels %v", s, r.labels())
	}
}
