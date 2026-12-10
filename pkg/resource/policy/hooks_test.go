// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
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

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	svcapitypes "github.com/aws-controllers-k8s/iam-controller/apis/v1alpha1"
)

func policyResource(annotations map[string]string, name, path *string) *resource {
	return &resource{
		ko: &svcapitypes.Policy{
			ObjectMeta: metav1.ObjectMeta{Annotations: annotations},
			Spec: svcapitypes.PolicySpec{
				Name: name,
				Path: path,
			},
		},
	}
}

func TestWithARNFromName(t *testing.T) {
	rm := &resourceManager{
		awsPartition: "aws-us-gov",
		awsAccountID: "123456789012",
	}
	tests := []struct {
		name        string
		specName    *string
		specPath    *string
		existingARN *string
		managed     bool
		wantARN     *string
	}{
		{
			name:     "name uses default path",
			specName: aws.String("p"),
			wantARN:  aws.String("arn:aws-us-gov:iam::123456789012:policy/p"),
		},
		{
			name:     "name and path",
			specName: aws.String("p"),
			specPath: aws.String("/team/"),
			wantARN:  aws.String("arn:aws-us-gov:iam::123456789012:policy/team/p"),
		},
		{
			name:        "existing ARN is kept",
			specName:    aws.String("p"),
			existingARN: aws.String("arn:aws:iam::111111111111:policy/x"),
			wantARN:     aws.String("arn:aws:iam::111111111111:policy/x"),
		},
		{
			name:     "path without trailing slash",
			specName: aws.String("p"),
			specPath: aws.String("/team"),
		},
		{
			name:     "empty name",
			specName: aws.String(""),
		},
		{
			name:     "managed resource without ARN is not looked up by name",
			specName: aws.String("p"),
			managed:  true,
		},
		{
			name: "no name",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := policyResource(nil, tt.specName, tt.specPath)
			if tt.existingARN != nil {
				arn := ackv1alpha1.AWSResourceName(*tt.existingARN)
				r.ko.Status.ACKResourceMetadata = &ackv1alpha1.ResourceMetadata{ARN: &arn}
			}
			if tt.managed {
				r.ko.Finalizers = []string{FinalizerString}
			}
			before := r.ko.DeepCopy()
			got := rm.withARNFromName(r)
			assert.Equal(t, before, r.ko)
			if tt.wantARN == nil {
				assert.Nil(t, got.ko.Status.ACKResourceMetadata)
				return
			}
			assert.Equal(t, *tt.wantARN, string(*got.ko.Status.ACKResourceMetadata.ARN))
		})
	}
}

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
