/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"

	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"

	apiv1alpha1 "github.com/openmcp-project/service-provider-argocd/api/v1alpha1"
	"github.com/openmcp-project/service-provider-argocd/internal/argocd"
)

func TestWaitForInstall(t *testing.T) {
	tests := []struct {
		name             string
		readiness        argocd.Readiness
		wantWaiting      bool
		wantRequeueAfter time.Duration
		wantReason       string
	}{
		{
			name:      "ready continues",
			readiness: argocd.ReadinessReady,
		},
		{
			name:             "pending requeues",
			readiness:        argocd.ReadinessPending,
			wantWaiting:      true,
			wantRequeueAfter: requeueInterval,
			wantReason:       reasonReconciling,
		},
		{
			name:        "stalled waits without requeue",
			readiness:   argocd.ReadinessStalled,
			wantWaiting: true,
			wantReason:  reasonStalled,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			obj := &apiv1alpha1.ArgoCD{}
			result, waiting := waitForInstall(obj, tc.readiness, "message")
			if waiting != tc.wantWaiting {
				t.Fatalf("waiting: got %v, want %v", waiting, tc.wantWaiting)
			}
			if result.RequeueAfter != tc.wantRequeueAfter {
				t.Errorf("RequeueAfter: got %v, want %v", result.RequeueAfter, tc.wantRequeueAfter)
			}
			if !tc.wantWaiting {
				return
			}
			if obj.Status.Phase != serviceprovider.StatusPhaseProgressing {
				t.Errorf("phase: got %q, want %q", obj.Status.Phase, serviceprovider.StatusPhaseProgressing)
			}
			cond := apimeta.FindStatusCondition(obj.Status.Conditions, serviceprovider.ServiceProviderConditionReady)
			if cond == nil || cond.Reason != tc.wantReason {
				t.Errorf("Ready condition reason: got %+v, want %q", cond, tc.wantReason)
			}
		})
	}
}
