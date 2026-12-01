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

package workload_identity_provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerrors "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/iam"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	smithy "github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
)

const (
	secondarySyncPendingMessage        = "Secondary sync required; resource will be requeued"
	deletionVerificationPendingMessage = "Waiting to verify workload identity provider deletion"
	deletionVerificationInterval       = 15 * time.Second
	resourceScopeOrganization          = "ORGANIZATION"
)

// customUpdateWorkloadIdentityProvider applies the provider's mutable fields.
// The provider has no Update operation: tags and the resource policy each
// have their own APIs.
func (rm *resourceManager) customUpdateWorkloadIdentityProvider(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdateWorkloadIdentityProvider")
	defer func() { exit(err) }()

	// Spec.OutboundSignerConfig is flagged by customPreCompare and reconciled by
	// syncX509Signers below.
	allowedDifferences := []string{"Spec.Tags", "Spec.PolicyDocument", "Spec.OutboundSignerConfig"}
	if desired.ko.Spec.ResourceScope == nil {
		// An omitted defaulted scope is repaired by late initialization after
		// this update hook returns.
		allowedDifferences = append(allowedDifferences, "Spec.ResourceScope")
	}
	if delta.DifferentExcept(allowedDifferences...) {
		immutableFields := make([]string, 0)
		for _, field := range []struct {
			path string
			name string
		}{
			{"Spec.Name", "spec.name"},
			{"Spec.Scheme", "spec.scheme"},
			{"Spec.Domain", "spec.domain"},
			{"Spec.ResourceScope", "spec.resourceScope"},
			{"Spec.Description", "spec.description"},
		} {
			if delta.DifferentAt(field.path) {
				immutableFields = append(immutableFields, field.name)
			}
		}
		return nil, ackerrors.NewTerminalError(fmt.Errorf(
			"immutable fields cannot be changed: %v", immutableFields,
		))
	}

	if delta.DifferentAt("Spec.Tags") {
		if err = rm.syncTags(ctx, desired, latest); err != nil {
			return nil, err
		}
	}
	if delta.DifferentAt("Spec.PolicyDocument") {
		if err = rm.syncResourcePolicy(ctx, desired); err != nil {
			return nil, err
		}
	}

	ko := desired.ko.DeepCopy()
	ko.Status = latest.ko.Status
	if delta.DifferentAt("Spec.OutboundSignerConfig") {
		notSynced, syncErr := rm.syncX509Signers(ctx, desired, latest)
		if syncErr != nil {
			return &resource{ko}, syncErr
		}
		if notSynced != nil {
			ackcondition.SetSynced(&resource{ko}, corev1.ConditionFalse, notSynced, nil)
			return &resource{ko}, nil
		}
	}
	ackcondition.SetSynced(&resource{ko}, corev1.ConditionTrue, nil, nil)
	return &resource{ko}, nil
}

// syncTags reconciles tags against latest.Spec.Tags, which
// GetWorkloadIdentityProvider already returns.
func (rm *resourceManager) syncTags(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.syncTags")
	defer func() { exit(err) }()

	fromTags, _ := convertToOrderedACKTags(latest.ko.Spec.Tags)
	toTags, toOrder := convertToOrderedACKTags(desired.ko.Spec.Tags)
	added, _, removed := ackcompare.GetTagsDifference(fromTags, toTags)
	arn := (*string)(desired.ko.Status.ACKResourceMetadata.ARN)

	// Add before remove, so a desired tag is never missing in between.
	if toAdd := fromACKTags(added, toOrder); len(toAdd) > 0 {
		tags := make([]svcsdktypes.Tag, 0, len(toAdd))
		for _, t := range toAdd {
			tags = append(tags, svcsdktypes.Tag{Key: t.Key, Value: t.Value})
		}
		_, err = rm.sdkapi.TagWorkloadIdentityProvider(ctx, &svcsdk.TagWorkloadIdentityProviderInput{
			WorkloadIdentityProviderArn: arn,
			Tags:                        tags,
		})
		rm.metrics.RecordAPICall("UPDATE", "TagWorkloadIdentityProvider", err)
		if err != nil {
			return err
		}
	}
	if toRemove := fromACKTags(removed, nil); len(toRemove) > 0 {
		keys := make([]string, 0, len(toRemove))
		for _, t := range toRemove {
			keys = append(keys, *t.Key)
		}
		_, err = rm.sdkapi.UntagWorkloadIdentityProvider(ctx, &svcsdk.UntagWorkloadIdentityProviderInput{
			WorkloadIdentityProviderArn: arn,
			TagKeys:                     keys,
		})
		rm.metrics.RecordAPICall("UPDATE", "UntagWorkloadIdentityProvider", err)
		if err != nil {
			return err
		}
	}
	return nil
}

// getResourcePolicy returns the provider's resource policy, or nil when it
// has none. Only ORGANIZATION-scoped providers can have one, so ACCOUNT
// providers skip the call.
func (rm *resourceManager) getResourcePolicy(
	ctx context.Context,
	r *resource,
) (policy *string, err error) {
	if r.ko.Spec.ResourceScope == nil || *r.ko.Spec.ResourceScope != resourceScopeOrganization {
		return nil, nil
	}
	resp, err := rm.sdkapi.GetWorkloadIdentityProviderResourcePolicy(ctx, &svcsdk.GetWorkloadIdentityProviderResourcePolicyInput{
		WorkloadIdentityProviderArn: (*string)(r.ko.Status.ACKResourceMetadata.ARN),
	})
	rm.metrics.RecordAPICall("READ_ONE", "GetWorkloadIdentityProviderResourcePolicy", err)
	if err != nil {
		if isNoSuchEntity(err) {
			return nil, nil
		}
		return nil, err
	}
	return resp.PolicyDocument, nil
}

func (rm *resourceManager) syncResourcePolicy(
	ctx context.Context,
	desired *resource,
) (err error) {
	arn := (*string)(desired.ko.Status.ACKResourceMetadata.ARN)
	if desired.ko.Spec.PolicyDocument == nil {
		_, err = rm.sdkapi.DeleteWorkloadIdentityProviderResourcePolicy(ctx, &svcsdk.DeleteWorkloadIdentityProviderResourcePolicyInput{
			WorkloadIdentityProviderArn: arn,
		})
		rm.metrics.RecordAPICall("DELETE", "DeleteWorkloadIdentityProviderResourcePolicy", err)
		if isNoSuchEntity(err) {
			return nil
		}
		return err
	}
	_, err = rm.sdkapi.PutWorkloadIdentityProviderResourcePolicy(ctx, &svcsdk.PutWorkloadIdentityProviderResourcePolicyInput{
		WorkloadIdentityProviderArn: arn,
		PolicyDocument:              desired.ko.Spec.PolicyDocument,
	})
	rm.metrics.RecordAPICall("UPDATE", "PutWorkloadIdentityProviderResourcePolicy", err)
	return err
}

func isNoSuchEntity(err error) bool {
	var awsErr smithy.APIError
	return err != nil && errors.As(err, &awsErr) && awsErr.ErrorCode() == "NoSuchEntity"
}
