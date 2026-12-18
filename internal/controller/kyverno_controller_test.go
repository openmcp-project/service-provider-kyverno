package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"

	apiv1alpha1 "github.com/openmcp-project/service-provider-kyverno/api/v1alpha1"
	internalstatus "github.com/openmcp-project/service-provider-kyverno/internal/status"
)

const (
	testTenantNamespace = "tenant"
	testReason          = "Reason"
	currentRevision     = "3.0.0@sha256:current"
	currentDigest       = "sha256:current"
	previousDigest      = "sha256:previous"
	latestCurrent       = "latest@sha256:current"
	latestPrevious      = "latest@sha256:previous"
)

func TestReconcileHelmReleaseStatus(t *testing.T) {
	const tenantNamespace = testTenantNamespace
	readyCondition := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: meta.ReadyCondition, Status: status, Reason: testReason, Message: "message"}}
	}
	staleReadyCondition := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: meta.ReadyCondition, Status: status, Reason: testReason, Message: "message", ObservedGeneration: 1}}
	}

	tests := []struct {
		name             string
		conditions       []metav1.Condition
		generation       int64
		ociRepository    bool
		ociGeneration    int64
		ociConditions    []metav1.Condition // nil: Ready=True for generation 0
		ociRevision      string
		hrDigest         string
		failureCount     int
		wantRequeueAfter time.Duration
		wantPhase        string
		wantFailureCount int
		wantMessage      string // substring of the Kyverno Ready condition message, if set
	}{
		{
			name:             "not yet processed by Flux requeues",
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			name:             "ready unknown requeues",
			conditions:       readyCondition(metav1.ConditionUnknown),
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			name:             "ready resets the failure count without requeue",
			conditions:       readyCondition(metav1.ConditionTrue),
			failureCount:     2,
			wantPhase:        serviceprovider.StatusPhaseReady,
			wantFailureCount: 0,
		},
		{
			name:             "failure below the limit requeues",
			conditions:       readyCondition(metav1.ConditionFalse),
			failureCount:     1,
			wantRequeueAfter: requeueAfterHelmReleaseFailure,
			wantFailureCount: 2,
		},
		{
			name:             "ready of an older generation requeues",
			conditions:       staleReadyCondition(metav1.ConditionTrue),
			generation:       2,
			failureCount:     2,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 2,
		},
		{
			name:             "failure of an older generation isn't counted",
			conditions:       staleReadyCondition(metav1.ConditionFalse),
			generation:       2,
			failureCount:     1,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 1,
		},
		{
			name:             "ready for the previous chart requeues without touching the failure count",
			conditions:       readyCondition(metav1.ConditionTrue),
			ociRepository:    true,
			ociRevision:      currentRevision,
			hrDigest:         previousDigest,
			failureCount:     2,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 2,
		},
		{
			name:             "failure for the previous chart isn't counted and backs off",
			conditions:       readyCondition(metav1.ConditionFalse),
			ociRepository:    true,
			ociRevision:      currentRevision,
			hrDigest:         previousDigest,
			failureCount:     1,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 1,
		},
		{
			name:             "ready for the current chart resets the failure count without requeue",
			conditions:       readyCondition(metav1.ConditionTrue),
			ociRepository:    true,
			ociRevision:      currentRevision,
			hrDigest:         currentDigest,
			failureCount:     2,
			wantPhase:        serviceprovider.StatusPhaseReady,
			wantFailureCount: 0,
		},
		{
			name:             "failure for the current chart is counted",
			conditions:       readyCondition(metav1.ConditionFalse),
			ociRepository:    true,
			ociRevision:      currentRevision,
			hrDigest:         currentDigest,
			failureCount:     1,
			wantRequeueAfter: requeueAfterHelmReleaseFailure,
			wantFailureCount: 2,
		},
		{
			name:             "ready for the current chart of a non-semver tag resets the failure count without requeue",
			conditions:       readyCondition(metav1.ConditionTrue),
			ociRepository:    true,
			ociRevision:      latestCurrent,
			hrDigest:         latestCurrent,
			failureCount:     2,
			wantPhase:        serviceprovider.StatusPhaseReady,
			wantFailureCount: 0,
		},
		{
			name:             "ready for the previous chart of a non-semver tag requeues without touching the failure count",
			conditions:       readyCondition(metav1.ConditionTrue),
			ociRepository:    true,
			ociRevision:      latestCurrent,
			hrDigest:         latestPrevious,
			failureCount:     2,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 2,
		},
		{
			// helm-controller failed resolving the values after a chart bump, so the digest stays on the previous
			// chart. The breaker never sees it, so back off instead of polling every 10s.
			name: "failure before attempting the current chart surfaces the error without counting it",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "ValuesError", Message: "ValuesError: boom"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason, Message: "Fulfilling prerequisites"},
			},
			ociRepository:    true,
			ociRevision:      currentRevision,
			hrDigest:         previousDigest,
			failureCount:     1,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 1,
			wantMessage:      "boom",
		},
		{
			// helm-controller can't build a client for the target cluster on the first install, so it never
			// records an attempted digest.
			name: "failure before the first install backs off without counting it",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "RESTClientError", Message: "RESTClientError: boom"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason, Message: "Fulfilling prerequisites"},
			},
			ociRepository:    true,
			ociRevision:      currentRevision,
			failureCount:     1,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 1,
			wantMessage:      "boom",
		},
		{
			// The previous chart is installed and Flux hasn't attempted the current one yet, so it is about to.
			name: "ready for the previous chart after a chart bump requeues fast",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "UpgradeSucceeded", Message: "Helm upgrade succeeded"},
			},
			ociRepository:    true,
			ociRevision:      currentRevision,
			hrDigest:         previousDigest,
			failureCount:     1,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 1,
		},
		{
			// helm-controller is running an action on the current chart and hasn't recorded its digest yet.
			name: "action in progress before the current chart is recorded requeues fast",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: meta.ProgressingReason, Message: "Running 'upgrade' action"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason},
			},
			ociRepository:    true,
			ociRevision:      currentRevision,
			hrDigest:         previousDigest,
			failureCount:     1,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 1,
		},
		{
			name: "stall before any attempt is counted",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: testReason, Message: "boom"},
				{Type: "Stalled", Status: metav1.ConditionTrue, Reason: testReason},
			},
			ociRepository:    true,
			ociRevision:      currentRevision,
			failureCount:     1,
			wantRequeueAfter: requeueAfterHelmReleaseFailure,
			wantFailureCount: 2,
		},
		{
			name:             "OCIRepository without artifact keeps the HelmRelease verdict",
			conditions:       readyCondition(metav1.ConditionFalse),
			ociRepository:    true,
			hrDigest:         previousDigest,
			failureCount:     1,
			wantRequeueAfter: requeueAfterHelmReleaseFailure,
			wantFailureCount: 2,
		},
		{
			name:             "ready for the artifact of an OCIRepository not reconciled for its current generation requeues",
			conditions:       readyCondition(metav1.ConditionTrue),
			ociRepository:    true,
			ociGeneration:    2,
			ociConditions:    staleReadyCondition(metav1.ConditionTrue),
			ociRevision:      "2.0.0@" + previousDigest,
			hrDigest:         previousDigest,
			failureCount:     2,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 2,
		},
		{
			name:             "OCIRepository not yet processed by Flux requeues",
			conditions:       readyCondition(metav1.ConditionTrue),
			ociRepository:    true,
			ociConditions:    []metav1.Condition{},
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			// source-controller after a failed fetch of a missing tag: it keeps Reconciling=True with
			// ProgressingWithRetry until a reconcile succeeds, so only Ready=False tells that it failed. Back off,
			// and don't count a HelmRelease failure.
			name:          "OCIRepository fetch failure backs off without counting a failure",
			conditions:    readyCondition(metav1.ConditionFalse),
			ociRepository: true,
			ociConditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: sourcev1.ReadOperationFailedReason, Message: "tag not found"},
				{Type: sourcev1.FetchFailedCondition, Status: metav1.ConditionTrue, Reason: sourcev1.ReadOperationFailedReason},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
			},
			ociRevision:      currentRevision,
			hrDigest:         currentDigest,
			failureCount:     1,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 1,
		},
		{
			// source-controller while it fetches the chart: Ready=Unknown, so keep checking quickly.
			name:          "OCIRepository fetching requeues fast without counting a failure",
			conditions:    readyCondition(metav1.ConditionFalse),
			ociRepository: true,
			ociConditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: meta.ProgressingReason, Message: "building artifact"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason},
			},
			ociRevision:      currentRevision,
			hrDigest:         currentDigest,
			failureCount:     1,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantFailureCount: 1,
		},
		{
			name:          "stalled OCIRepository fails without requeue or counting a failure",
			conditions:    readyCondition(metav1.ConditionFalse),
			ociRepository: true,
			ociConditions: append(readyCondition(metav1.ConditionFalse),
				metav1.Condition{Type: "Stalled", Status: metav1.ConditionTrue, Reason: testReason}),
			ociRevision:      currentRevision,
			hrDigest:         currentDigest,
			failureCount:     1,
			wantPhase:        internalstatus.StatusPhaseFailed,
			wantFailureCount: 1,
		},
		{
			name:             "failure at the limit gives up",
			conditions:       readyCondition(metav1.ConditionFalse),
			failureCount:     helmReleaseMaxFailures - 1,
			wantFailureCount: helmReleaseMaxFailures,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hr := &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace, Generation: tc.generation},
				Status:     helmv2.HelmReleaseStatus{Conditions: tc.conditions, LastAttemptedRevisionDigest: tc.hrDigest},
			}
			objs := []client.Object{hr}
			if tc.ociRepository {
				ociRepo := &sourcev1.OCIRepository{
					ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Namespace: tenantNamespace, Generation: tc.ociGeneration},
					Status:     sourcev1.OCIRepositoryStatus{Conditions: tc.ociConditions},
				}
				if tc.ociConditions == nil {
					ociRepo.Status.Conditions = readyCondition(metav1.ConditionTrue)
				}
				if tc.ociRevision != "" {
					ociRepo.Status.Artifact = &meta.Artifact{Revision: tc.ociRevision}
				}
				objs = append(objs, ociRepo)
			}
			platformClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()
			r := &KyvernoReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}
			obj := &apiv1alpha1.Kyverno{}
			obj.Status.HelmReleaseFailureCount = tc.failureCount

			res, err := r.reconcileHelmReleaseStatus(context.Background(), obj, tenantNamespace)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.RequeueAfter != tc.wantRequeueAfter {
				t.Errorf("RequeueAfter: got %v, want %v", res.RequeueAfter, tc.wantRequeueAfter)
			}
			if tc.wantPhase != "" && obj.Status.Phase != tc.wantPhase {
				t.Errorf("phase: got %q, want %q", obj.Status.Phase, tc.wantPhase)
			}
			if obj.Status.HelmReleaseFailureCount != tc.wantFailureCount {
				t.Errorf("failure count: got %d, want %d", obj.Status.HelmReleaseFailureCount, tc.wantFailureCount)
			}
			if tc.wantMessage != "" {
				ready := apimeta.FindStatusCondition(obj.Status.Conditions, meta.ReadyCondition)
				if ready == nil || !strings.Contains(ready.Message, tc.wantMessage) {
					t.Errorf("Ready condition message: got %+v, want it to contain %q", ready, tc.wantMessage)
				}
			}
		})
	}
}

func TestReconcileHelmReleaseStatus_OCIRepositoryGetError(t *testing.T) {
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: testTenantNamespace},
		Status: helmv2.HelmReleaseStatus{
			Conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Reason: testReason}},
		},
	}
	platformClient := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(hr).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*sourcev1.OCIRepository); ok {
					return errors.New("boom")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &KyvernoReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}

	if _, err := r.reconcileHelmReleaseStatus(context.Background(), &apiv1alpha1.Kyverno{}, testTenantNamespace); err == nil {
		t.Fatal("expected an error")
	}
}

func TestArtifactDigest(t *testing.T) {
	for revision, want := range map[string]string{
		"3.0.0@sha256:abc": "sha256:abc",
		"sha256:abc":       "sha256:abc",
	} {
		if got := artifactDigest(revision); got != want {
			t.Errorf("artifactDigest(%q): got %q, want %q", revision, got, want)
		}
	}
}

func TestAttemptedArtifact(t *testing.T) {
	tests := []struct {
		revision, lastAttempted string
		want                    bool
	}{
		{"3.0.0@sha256:a", "sha256:a", true},
		{"latest@sha256:a", "latest@sha256:a", true},
		{"sha256:a", "sha256:a", true},
		{"latest@sha256:a", "sha256:b", false},
		{"3.0.0@sha256:a", "sha256:b", false},
	}
	for _, tc := range tests {
		if got := attemptedArtifact(tc.lastAttempted, tc.revision); got != tc.want {
			t.Errorf("attemptedArtifact(%q, %q): got %v, want %v", tc.lastAttempted, tc.revision, got, tc.want)
		}
	}
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}
