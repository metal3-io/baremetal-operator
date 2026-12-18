//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Env vars shared by every "ramp scale until degradation" test. The same
// knobs apply to all ramp tests; run specs individually (GINKGO_FOCUS) with
// different env var values if one needs a different step/threshold than
// another.
const (
	envRampStartScale     = "SCALABILITY_FAKEIPA_RAMP_START"
	envRampStepScale      = "SCALABILITY_FAKEIPA_RAMP_STEP"
	envRampMaxScale       = "SCALABILITY_FAKEIPA_RAMP_MAX"
	envRampRoundTimeout   = "SCALABILITY_FAKEIPA_RAMP_ROUND_TIMEOUT"
	envRampTimeMultiplier = "SCALABILITY_FAKEIPA_RAMP_TIME_MULTIPLIER"

	defaultRampStart          = 5
	defaultRampStep           = 5
	defaultRampMax            = 25
	defaultRampRoundTimeout   = 15 * time.Minute
	defaultRampTimeMultiplier = 2.0
)

// rampConfig holds the shared tuning knobs for every degradation ramp.
type rampConfig struct {
	start          int
	step           int
	maxScale       int
	roundTimeout   time.Duration
	timeMultiplier float64
}

func loadRampConfig() rampConfig {
	return rampConfig{
		start:          getEnvIntFakeIPA(envRampStartScale, defaultRampStart),
		step:           getEnvIntFakeIPA(envRampStepScale, defaultRampStep),
		maxScale:       getEnvIntFakeIPA(envRampMaxScale, defaultRampMax),
		roundTimeout:   getEnvDurationFakeIPA(envRampRoundTimeout, defaultRampRoundTimeout),
		timeMultiplier: getEnvFloatFakeIPA(envRampTimeMultiplier, defaultRampTimeMultiplier),
	}
}

// bmhStatusSnapshot is a point-in-time read of the fields the ramps need from
// a BareMetalHost: current state and error.
type bmhStatusSnapshot struct {
	Name      string
	State     metal3api.ProvisioningState
	ErrorType metal3api.ErrorType
}

// fetchBMHStatuses reads every BMH in namespace with a single List call
// and returns a snapshot of the fields the ramps care about for each named
// host, in names order. One List per poll (rather than one Get per host)
// keeps the poll cost flat as the host count grows, so client-side rate
// limiting doesn't inflate the measured round durations. Named hosts missing
// from the List (e.g. already deleted) are silently skipped, and if the List
// itself fails the snapshot is empty, so the caller just polls again.
func fetchBMHStatuses(ctx context.Context, cl client.Client, namespace string, names []string) []bmhStatusSnapshot {
	list := &metal3api.BareMetalHostList{}
	if err := cl.List(ctx, list, client.InNamespace(namespace)); err != nil {
		Logf("WARNING: failed to list BMHs in namespace %s: %v", namespace, err)
		return nil
	}
	byName := make(map[string]*metal3api.BareMetalHost, len(list.Items))
	for i := range list.Items {
		byName[list.Items[i].Name] = &list.Items[i]
	}

	snapshots := make([]bmhStatusSnapshot, 0, len(names))
	for _, name := range names {
		current, ok := byName[name]
		if !ok {
			continue
		}
		snapshots = append(snapshots, bmhStatusSnapshot{
			Name:      current.Name,
			State:     current.Status.Provisioning.State,
			ErrorType: current.Status.ErrorType,
		})
	}
	return snapshots
}

// statusPollInterval is how often waitForHostsReachState re-reads BMH status.
const statusPollInterval = 5 * time.Second

// waitForHostsReachState polls (rather than using Gomega's Eventually) until
// every named host reaches target or timeout elapses, returning whichever
// comes first without failing the spec: a round timing out is itself a
// degradation signal for these ramps, not a test bug.
func waitForHostsReachState(ctx context.Context, cl client.Client, namespace string, names []string, target metal3api.ProvisioningState, timeout time.Duration) (reachedAll bool, snapshots []bmhStatusSnapshot) {
	deadline := time.Now().Add(timeout)
	for {
		snapshots = fetchBMHStatuses(ctx, cl, namespace, names)
		reached := 0
		for _, s := range snapshots {
			if s.State == target {
				reached++
			}
		}
		if reached == len(names) {
			return true, snapshots
		}
		if time.Now().After(deadline) {
			return false, snapshots
		}
		time.Sleep(statusPollInterval)
	}
}

// cumulativeRampResult summarizes a standing-population ramp.
type cumulativeRampResult struct {
	Mode              string
	MaxCleanScale     int
	DegradedAtScale   int
	DegradationReason string
}

// runCumulativeStateRamp keeps growing a standing population of BMHs (never
// deleted between rounds) by rampConfig.step at a time until "signs of
// instability" - any tracked host (old or new) showing a BMH error, a
// round's wait time exceeding rampConfig.timeMultiplier times the first
// round's baseline, or a round timing out outright - or until
// rampConfig.maxScale (safety cap) is reached. imageSpec nil drives hosts to
// Available; set it to drive them to Provisioned instead. Every created BMH
// is appended to *createdBMHs for the spec's AfterEach to clean up.
func runCumulativeStateRamp(ctx context.Context, clusterProxy framework.ClusterProxy, mode, namespace string, lab *fakeIPALab, imageSpec *metal3api.Image, targetState metal3api.ProvisioningState, createdBMHs *[]metal3api.BareMetalHost) cumulativeRampResult {
	cfg := loadRampConfig()
	cl := clusterProxy.GetClient()
	systems := lab.Systems()

	var allNames []string
	total := 0
	var baselineDuration time.Duration
	round := 0

	for {
		round++
		batchSize := cfg.step
		if round == 1 {
			batchSize = cfg.start
		}
		if total+batchSize > cfg.maxScale {
			Logf("[%s] Reached configured safety max scale %d without detecting degradation", mode, cfg.maxScale)
			return cumulativeRampResult{Mode: mode, MaxCleanScale: total}
		}
		Expect(len(systems)).To(BeNumerically(">=", total+batchSize),
			"Fake IPA lab only has %d fake systems; run hack/fakeipa-lab-up.sh with at least %d before this ramp", len(systems), total+batchSize)

		By(fmt.Sprintf("[%s] Round %d: growing from %d to %d hosts", mode, round, total, total+batchSize))
		for i := total; i < total+batchSize; i++ {
			hostName := fmt.Sprintf("bmh-%s-%04d", mode, i)
			bmh := newFakeIPABMH(ctx, cl, namespace, hostName, i, systems[i], imageSpec)
			Expect(cl.Create(ctx, &bmh)).To(Succeed(), "Failed to create BMH %s", hostName)
			*createdBMHs = append(*createdBMHs, bmh)
			allNames = append(allNames, hostName)
		}

		roundStart := time.Now()
		reachedAll, snapshots := waitForHostsReachState(ctx, cl, namespace, allNames, targetState, cfg.roundTimeout)
		roundDuration := time.Since(roundStart)
		total += batchSize

		errCount := 0
		for _, s := range snapshots {
			if s.ErrorType != "" {
				errCount++
				Logf("WARNING: BMH %s has error: %s", s.Name, s.ErrorType)
			}
		}

		memMB, err := sampleIronicMemoryMB(ctx, clusterProxy, ironicNamespace)
		if err != nil {
			Logf("WARNING: failed to sample Ironic memory: %v", err)
		}

		Logf("=== %s ramp round %d: %d hosts, round duration %.1fs, errors %d, memory %.1f MiB ===",
			mode, round, total, roundDuration.Seconds(), errCount, memMB)
		if data, jsonErr := json.Marshal(map[string]any{
			"mode": mode, "round": round, "totalHosts": total,
			"roundDurationSec": roundDuration.Seconds(), "errorCount": errCount,
			"ironicMemoryMb": memMB,
		}); jsonErr == nil {
			Logf("  JSON: %s", data)
		}

		if round == 1 {
			baselineDuration = roundDuration
		}

		if !reachedAll {
			reason := fmt.Sprintf("round timed out after %s before all %d hosts reached %s", cfg.roundTimeout, total, targetState)
			Logf("[%s] DEGRADATION: %s", mode, reason)
			return cumulativeRampResult{Mode: mode, MaxCleanScale: total - batchSize, DegradedAtScale: total, DegradationReason: reason}
		}
		if errCount > 0 {
			reason := fmt.Sprintf("%d of %d hosts show errors", errCount, total)
			Logf("[%s] DEGRADATION: %s", mode, reason)
			return cumulativeRampResult{Mode: mode, MaxCleanScale: total - batchSize, DegradedAtScale: total, DegradationReason: reason}
		}
		if round > 1 && baselineDuration > 0 && float64(roundDuration) > cfg.timeMultiplier*float64(baselineDuration) {
			reason := fmt.Sprintf("round duration %.1fs exceeded %.1fx baseline %.1fs", roundDuration.Seconds(), cfg.timeMultiplier, baselineDuration.Seconds())
			Logf("[%s] DEGRADATION: %s", mode, reason)
			return cumulativeRampResult{Mode: mode, MaxCleanScale: total - batchSize, DegradedAtScale: total, DegradationReason: reason}
		}
	}
}
