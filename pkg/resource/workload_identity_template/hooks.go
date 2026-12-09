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

package workload_identity_template

import (
	"context"
	"errors"
	"fmt"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/iam"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	smithy "github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"

	svcapitypes "github.com/aws-controllers-k8s/iam-controller/apis/v1alpha1"
)

func validateCreateInput(desired *resource) error {
	spec := &desired.ko.Spec
	if spec.TemplateDefinition == nil || spec.WorkloadIdentityProviderRef == nil {
		return nil
	}
	if spec.WorkloadIdentityProviderARN == nil {
		return ackerr.NewTerminalError(fmt.Errorf("workloadIdentityProviderRef did not resolve"))
	}
	if replacement, ok := spec.TemplateDefinition.ReplacementValues["WorkloadIdentityProviderArn"]; ok {
		if replacement == nil || len(replacement.Values) != 1 || replacement.Values[0] == nil ||
			*replacement.Values[0] != *spec.WorkloadIdentityProviderARN {
			return ackerr.NewTerminalError(fmt.Errorf("templateDefinition.replacementValues.WorkloadIdentityProviderArn conflicts with workloadIdentityProviderRef"))
		}
	}
	return nil
}

func prepareCreateInput(
	desired *resource,
	input *svcsdk.CreateWorkloadIdentityTemplateInput,
) {
	if desired.ko.Spec.TemplateDefinition == nil {
		return
	}
	if isBackendRecreation(desired) {
		input.TemplateDefinition = nil
		return
	}

	if desired.ko.Spec.WorkloadIdentityProviderRef != nil {
		if input.TemplateDefinition.ReplacementValues == nil {
			input.TemplateDefinition.ReplacementValues = map[string]svcsdktypes.WorkloadIdentityReplacementValueEntry{}
		}
		// Every template definition requires WorkloadIdentityProviderArn. Resolve
		// the ACK provider reference into that replacement value.
		input.TemplateDefinition.ReplacementValues["WorkloadIdentityProviderArn"] = svcsdktypes.WorkloadIdentityReplacementValueEntry{
			Values: []string{*desired.ko.Spec.WorkloadIdentityProviderARN},
		}
		input.WorkloadIdentityProviderArn = nil
	}
}

func setDefinitionCreateOutput(
	desired *resource,
	resp *svcsdk.CreateWorkloadIdentityTemplateOutput,
	ko *svcapitypes.WorkloadIdentityTemplate,
) {
	if desired.ko.Spec.TemplateDefinition != nil && !isBackendRecreation(desired) &&
		resp.Description != nil && *resp.Description != "" {
		ko.Spec.Description = resp.Description
	}
}

func isBackendRecreation(r *resource) bool {
	return r.ko.Status.ACKResourceMetadata != nil && r.ko.Status.ACKResourceMetadata.ARN != nil
}

// customUpdateWorkloadIdentityTemplate applies the template's mutable
// fields. The template has no Update operation: tags and the attestation
// policy each have their own APIs.
func (rm *resourceManager) customUpdateWorkloadIdentityTemplate(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdateWorkloadIdentityTemplate")
	defer func() { exit(err) }()

	allowedDifferences := []string{"Spec.Tags", "Spec.AttestationPolicy"}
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
			{"Spec.Description", "spec.description"},
			{"Spec.ResourceScope", "spec.resourceScope"},
			{"Spec.WorkloadIdentityProviderARN", "spec.workloadIdentityProviderARN"},
			{"Spec.WorkloadIdentityProviderRef", "spec.workloadIdentityProviderRef"},
			{"Spec.PathPrefix", "spec.pathPrefix"},
			{"Spec.PathPattern", "spec.pathPattern"},
			{"Spec.TemplateDefinition", "spec.templateDefinition"},
		} {
			if delta.DifferentAt(field.path) {
				immutableFields = append(immutableFields, field.name)
			}
		}
		return nil, ackerr.NewTerminalError(fmt.Errorf(
			"immutable fields cannot be changed: %v", immutableFields,
		))
	}

	if delta.DifferentAt("Spec.Tags") {
		if err = rm.syncTags(ctx, desired, latest); err != nil {
			return nil, err
		}
	}
	if delta.DifferentAt("Spec.AttestationPolicy") {
		if err = rm.syncAttestationPolicy(ctx, desired); err != nil {
			return nil, err
		}
	}

	ko := desired.ko.DeepCopy()
	ko.Status = latest.ko.Status
	ackcondition.SetSynced(&resource{ko}, corev1.ConditionTrue, nil, nil)
	return &resource{ko}, nil
}

// syncTags reconciles tags against latest.Spec.Tags, which
// GetWorkloadIdentityTemplate already returns.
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
		_, err = rm.sdkapi.TagWorkloadIdentityTemplate(ctx, &svcsdk.TagWorkloadIdentityTemplateInput{
			WorkloadIdentityTemplateArn: arn,
			Tags:                        tags,
		})
		rm.metrics.RecordAPICall("UPDATE", "TagWorkloadIdentityTemplate", err)
		if err != nil {
			return err
		}
	}
	if toRemove := fromACKTags(removed, nil); len(toRemove) > 0 {
		keys := make([]string, 0, len(toRemove))
		for _, t := range toRemove {
			keys = append(keys, *t.Key)
		}
		_, err = rm.sdkapi.UntagWorkloadIdentityTemplate(ctx, &svcsdk.UntagWorkloadIdentityTemplateInput{
			WorkloadIdentityTemplateArn: arn,
			TagKeys:                     keys,
		})
		rm.metrics.RecordAPICall("UPDATE", "UntagWorkloadIdentityTemplate", err)
		if err != nil {
			return err
		}
	}
	return nil
}

// getAttestationPolicy returns the template's attestation policy, or nil
// when it has none.
func (rm *resourceManager) getAttestationPolicy(
	ctx context.Context,
	r *resource,
) (*string, error) {
	resp, err := rm.sdkapi.GetWorkloadIdentityTemplateAttestationPolicy(ctx, &svcsdk.GetWorkloadIdentityTemplateAttestationPolicyInput{
		WorkloadIdentityTemplateArn: (*string)(r.ko.Status.ACKResourceMetadata.ARN),
	})
	rm.metrics.RecordAPICall("READ_ONE", "GetWorkloadIdentityTemplateAttestationPolicy", err)
	if err != nil {
		if isNoSuchEntity(err) {
			return nil, nil
		}
		return nil, err
	}
	return resp.AttestationPolicy, nil
}

func (rm *resourceManager) syncAttestationPolicy(
	ctx context.Context,
	desired *resource,
) (err error) {
	arn := (*string)(desired.ko.Status.ACKResourceMetadata.ARN)
	if desired.ko.Spec.AttestationPolicy == nil {
		_, err = rm.sdkapi.DeleteWorkloadIdentityTemplateAttestationPolicy(ctx, &svcsdk.DeleteWorkloadIdentityTemplateAttestationPolicyInput{
			WorkloadIdentityTemplateArn: arn,
		})
		rm.metrics.RecordAPICall("DELETE", "DeleteWorkloadIdentityTemplateAttestationPolicy", err)
		if isNoSuchEntity(err) {
			return nil
		}
		return err
	}
	_, err = rm.sdkapi.PutWorkloadIdentityTemplateAttestationPolicy(ctx, &svcsdk.PutWorkloadIdentityTemplateAttestationPolicyInput{
		WorkloadIdentityTemplateArn: arn,
		AttestationPolicy:           desired.ko.Spec.AttestationPolicy,
	})
	rm.metrics.RecordAPICall("UPDATE", "PutWorkloadIdentityTemplateAttestationPolicy", err)
	return err
}

func isNoSuchEntity(err error) bool {
	var awsErr smithy.APIError
	return err != nil && errors.As(err, &awsErr) && awsErr.ErrorCode() == "NoSuchEntity"
}
