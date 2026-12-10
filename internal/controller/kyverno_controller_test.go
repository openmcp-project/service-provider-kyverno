package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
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
	currentRevision     = "3.0.0@sha256:current"
	currentDigest       = "sha256:current"
	previousDigest      = "sha256:previous"
)

func TestReconcileHelmReleaseStatus(t *testing.T) {
	const tenantNamespace = testTenantNamespace
	readyCondition := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: "Ready", Status: status, Reason: "Reason", Message: "message"}}
	}
	staleReadyCondition := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: "Ready", Status: status, Reason: "Reason", Message: "message", ObservedGeneration: 1}}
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
			name:             "failure for the previous chart isn't counted",
			conditions:       readyCondition(metav1.ConditionFalse),
			ociRepository:    true,
			ociRevision:      currentRevision,
			hrDigest:         previousDigest,
			failureCount:     1,
			wantRequeueAfter: progressCheckInterval,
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
			name:             "OCIRepository not ready requeues without counting a failure",
			conditions:       readyCondition(metav1.ConditionFalse),
			ociRepository:    true,
			ociConditions:    readyCondition(metav1.ConditionFalse),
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
				metav1.Condition{Type: "Stalled", Status: metav1.ConditionTrue, Reason: "Reason"}),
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
		})
	}
}

func TestReconcileHelmReleaseStatus_OCIRepositoryGetError(t *testing.T) {
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: testTenantNamespace},
		Status: helmv2.HelmReleaseStatus{
			Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reason"}},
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
