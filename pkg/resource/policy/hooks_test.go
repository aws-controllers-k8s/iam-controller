// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package policy

import (
	"errors"
	"strings"
	"testing"

	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"

	svcapitypes "github.com/aws-controllers-k8s/iam-controller/apis/v1alpha1"
)

func TestCheckPolicyNotInUse(t *testing.T) {
	i := func(v int64) *int64 { return &v }
	tests := []struct {
		name         string
		attached     *int64
		boundary     *int64
		wantRequeue  bool
		wantContains string
	}{
		{name: "counts unset"},
		{name: "counts zero", attached: i(0), boundary: i(0)},
		{name: "attached", attached: i(2), boundary: i(0), wantRequeue: true, wantContains: "attached to 2 "},
		{name: "permissions boundary", attached: i(0), boundary: i(1), wantRequeue: true, wantContains: "boundary by 1 "},
		{name: "both", attached: i(1), boundary: i(3), wantRequeue: true, wantContains: "boundary by 3 "},
	}
	rm := &resourceManager{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ko := &svcapitypes.Policy{}
			ko.Status.AttachmentCount = tc.attached
			ko.Status.PermissionsBoundaryUsageCount = tc.boundary
			err := rm.checkPolicyNotInUse(&resource{ko})
			if !tc.wantRequeue {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var after *ackrequeue.RequeueNeededAfter
			if !errors.As(err, &after) {
				t.Fatalf("expected RequeueNeededAfter, got %v", err)
			}
			if after.Duration() != policyInUseRequeueDelay {
				t.Errorf("unexpected delay %v", after.Duration())
			}
			if !strings.Contains(err.Error(), tc.wantContains) {
				t.Errorf("message %q does not contain %q", err.Error(), tc.wantContains)
			}
		})
	}
}
