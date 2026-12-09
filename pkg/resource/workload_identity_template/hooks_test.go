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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svcapitypes "github.com/aws-controllers-k8s/iam-controller/apis/v1alpha1"
)

const testARN = "arn:aws:iam::111122223333:workload-identity-template/example"

// fakeIAM records the query Action of every request and answers with the
// awsQuery result body configured for that action, or with the configured
// error code.
type fakeIAM struct {
	actions []string
	results map[string]string
	errors  map[string]string
}

func (c *fakeIAM) Do(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	action := form.Get("Action")
	c.actions = append(c.actions, action)

	status := http.StatusOK
	respBody := fmt.Sprintf(
		`<%[1]sResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><%[1]sResult>%[2]s</%[1]sResult><ResponseMetadata><RequestId>test</RequestId></ResponseMetadata></%[1]sResponse>`,
		action, c.results[action],
	)
	if code, ok := c.errors[action]; ok {
		status = http.StatusNotFound
		respBody = fmt.Sprintf(
			`<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><Error><Type>Sender</Type><Code>%s</Code><Message>test</Message></Error><RequestId>test</RequestId></ErrorResponse>`,
			code,
		)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"text/xml"}},
		Body:       io.NopCloser(strings.NewReader(respBody)),
		Request:    req,
	}, nil
}

func newTestManager(fake *fakeIAM) *resourceManager {
	return &resourceManager{
		metrics: ackmetrics.NewMetrics("iam"),
		sdkapi: svcsdk.New(svcsdk.Options{
			Region:      "us-east-1",
			Credentials: aws.AnonymousCredentials{},
			HTTPClient:  fake,
			Retryer:     aws.NopRetryer{},
		}),
	}
}

func template(policy *string, tags ...*svcapitypes.Tag) *resource {
	arn := ackv1alpha1.AWSResourceName(testARN)
	return &resource{ko: &svcapitypes.WorkloadIdentityTemplate{
		Spec: svcapitypes.WorkloadIdentityTemplateSpec{
			AttestationPolicy: policy,
			Tags:              tags,
		},
		Status: svcapitypes.WorkloadIdentityTemplateStatus{
			ACKResourceMetadata: &ackv1alpha1.ResourceMetadata{ARN: &arn},
		},
	}}
}

func tag(k, v string) *svcapitypes.Tag {
	return &svcapitypes.Tag{Key: aws.String(k), Value: aws.String(v)}
}

func TestSyncTags(t *testing.T) {
	tests := []struct {
		name    string
		latest  []*svcapitypes.Tag
		desired []*svcapitypes.Tag
		want    []string
	}{
		{"no change", []*svcapitypes.Tag{tag("a", "1")}, []*svcapitypes.Tag{tag("a", "1")}, nil},
		{"add", nil, []*svcapitypes.Tag{tag("a", "1")}, []string{"TagWorkloadIdentityTemplate"}},
		{"remove", []*svcapitypes.Tag{tag("a", "1")}, nil, []string{"UntagWorkloadIdentityTemplate"}},
		{"changed value is a tag only", []*svcapitypes.Tag{tag("a", "1")}, []*svcapitypes.Tag{tag("a", "2")}, []string{"TagWorkloadIdentityTemplate"}},
		{
			"add and remove tags before untagging",
			[]*svcapitypes.Tag{tag("old", "1")},
			[]*svcapitypes.Tag{tag("new", "1")},
			[]string{"TagWorkloadIdentityTemplate", "UntagWorkloadIdentityTemplate"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeIAM{}
			err := newTestManager(fake).syncTags(context.Background(),
				template(nil, tc.desired...), template(nil, tc.latest...))
			require.NoError(t, err)
			assert.Equal(t, tc.want, fake.actions)
		})
	}
}

func TestSyncAttestationPolicy(t *testing.T) {
	fake := &fakeIAM{}
	require.NoError(t, newTestManager(fake).syncAttestationPolicy(context.Background(),
		template(aws.String(`{"Version":"2012-10-17","Statement":[]}`))))
	assert.Equal(t, []string{"PutWorkloadIdentityTemplateAttestationPolicy"}, fake.actions)

	fake = &fakeIAM{}
	require.NoError(t, newTestManager(fake).syncAttestationPolicy(context.Background(), template(nil)))
	assert.Equal(t, []string{"DeleteWorkloadIdentityTemplateAttestationPolicy"}, fake.actions)

	// Removing a policy that is already gone is not an error.
	fake = &fakeIAM{errors: map[string]string{"DeleteWorkloadIdentityTemplateAttestationPolicy": "NoSuchEntity"}}
	require.NoError(t, newTestManager(fake).syncAttestationPolicy(context.Background(), template(nil)))
}

func TestGetAttestationPolicy(t *testing.T) {
	doc := `{"Version":"2012-10-17","Statement":[{"Sid":"a+b","Effect":"Allow"}]}`
	fake := &fakeIAM{results: map[string]string{
		"GetWorkloadIdentityTemplateAttestationPolicy": "<WorkloadIdentityTemplateArn>" + testARN + "</WorkloadIdentityTemplateArn><AttestationPolicy>" + doc + "</AttestationPolicy>",
	}}
	policy, err := newTestManager(fake).getAttestationPolicy(context.Background(), template(nil))
	require.NoError(t, err)
	require.NotNil(t, policy)
	assert.Equal(t, doc, *policy)

	fake = &fakeIAM{errors: map[string]string{"GetWorkloadIdentityTemplateAttestationPolicy": "NoSuchEntity"}}
	policy, err = newTestManager(fake).getAttestationPolicy(context.Background(), template(nil))
	require.NoError(t, err)
	assert.Nil(t, policy)
}

func definitionResource() *resource {
	return &resource{ko: &svcapitypes.WorkloadIdentityTemplate{
		Spec: svcapitypes.WorkloadIdentityTemplateSpec{
			Tags: []*svcapitypes.Tag{tag("purpose", "test")},
			TemplateDefinition: &svcapitypes.WorkloadIdentityTemplateDefinitionType{
				TemplateDefinitionARN: aws.String("arn:aws:iam::aws:workload-identity-template-definition/eks.amazonaws.com/account-provider-default:1"),
				ReplacementValues: map[string]*svcapitypes.WorkloadIdentityReplacementValueEntry{
					"Name": {Values: []*string{aws.String("example")}},
				},
			},
		},
	}}
}

func TestPrepareCreateInputFromDefinition(t *testing.T) {
	desired := definitionResource()
	desired.ko.Spec.WorkloadIdentityProviderARN = aws.String("arn:aws:iam::111122223333:workload-identity-provider/example")
	desired.ko.Spec.WorkloadIdentityProviderRef = &ackv1alpha1.AWSResourceReferenceWrapper{}

	require.NoError(t, validateCreateInput(desired))
	input, err := newTestManager(&fakeIAM{}).newCreateRequestPayload(context.Background(), desired)
	require.NoError(t, err)
	prepareCreateInput(desired, input)

	require.NotNil(t, input.TemplateDefinition)
	assert.Nil(t, input.Name)
	assert.Nil(t, input.WorkloadIdentityProviderArn)
	assert.Nil(t, input.PathPattern)
	assert.Nil(t, input.AttestationPolicy)
	assert.Len(t, input.Tags, 1)
	provider := input.TemplateDefinition.ReplacementValues["WorkloadIdentityProviderArn"]
	assert.Equal(t, []string{"arn:aws:iam::111122223333:workload-identity-provider/example"}, provider.Values)
}

func TestPrepareCreateInputForBackendRecreation(t *testing.T) {
	desired := definitionResource()
	arn := ackv1alpha1.AWSResourceName(testARN)
	desired.ko.Status.ACKResourceMetadata = &ackv1alpha1.ResourceMetadata{ARN: &arn}
	desired.ko.Spec.Name = aws.String("example")
	desired.ko.Spec.WorkloadIdentityProviderARN = aws.String("arn:aws:iam::111122223333:workload-identity-provider/example")
	desired.ko.Spec.PathPattern = aws.String("{aws:RequestedRegion}/example")
	desired.ko.Spec.PathPrefix = aws.String("current")
	desired.ko.Spec.ResourceScope = aws.String("ACCOUNT")
	desired.ko.Spec.AttestationPolicy = aws.String(`{"Version":"2012-10-17","Statement":[]}`)

	require.NoError(t, validateCreateInput(desired))
	input, err := newTestManager(&fakeIAM{}).newCreateRequestPayload(context.Background(), desired)
	require.NoError(t, err)
	prepareCreateInput(desired, input)

	assert.Nil(t, input.TemplateDefinition)
	assert.Equal(t, "example", aws.ToString(input.Name))
	assert.Equal(t, "arn:aws:iam::111122223333:workload-identity-provider/example", aws.ToString(input.WorkloadIdentityProviderArn))
	assert.Equal(t, "{aws:RequestedRegion}/example", aws.ToString(input.PathPattern))
	assert.Equal(t, "current", aws.ToString(input.PathPrefix))
	assert.Equal(t, "ACCOUNT", string(input.ResourceScope))
	assert.Equal(t, `{"Version":"2012-10-17","Statement":[]}`, aws.ToString(input.AttestationPolicy))
}

func TestValidateCreateInput(t *testing.T) {
	t.Run("IAM validates caller-authored required fields", func(t *testing.T) {
		desired := &resource{ko: &svcapitypes.WorkloadIdentityTemplate{}}
		require.NoError(t, validateCreateInput(desired))
	})

	t.Run("IAM validates concrete fields supplied with a definition", func(t *testing.T) {
		desired := definitionResource()
		desired.ko.Spec.AttestationPolicy = aws.String(`{"Version":"2012-10-17","Statement":[]}`)
		require.NoError(t, validateCreateInput(desired))
		input, err := newTestManager(&fakeIAM{}).newCreateRequestPayload(context.Background(), desired)
		require.NoError(t, err)
		prepareCreateInput(desired, input)
		assert.Equal(t, desired.ko.Spec.AttestationPolicy, input.AttestationPolicy)
	})

	t.Run("provider reference must resolve", func(t *testing.T) {
		desired := definitionResource()
		desired.ko.Spec.WorkloadIdentityProviderRef = &ackv1alpha1.AWSResourceReferenceWrapper{}
		assert.EqualError(t, validateCreateInput(desired), "workloadIdentityProviderRef did not resolve")
	})

	t.Run("provider reference must agree with replacement", func(t *testing.T) {
		desired := definitionResource()
		desired.ko.Spec.WorkloadIdentityProviderARN = aws.String("arn:aws:iam::111122223333:workload-identity-provider/resolved")
		desired.ko.Spec.WorkloadIdentityProviderRef = &ackv1alpha1.AWSResourceReferenceWrapper{}
		desired.ko.Spec.TemplateDefinition.ReplacementValues["WorkloadIdentityProviderArn"] = &svcapitypes.WorkloadIdentityReplacementValueEntry{
			Values: []*string{aws.String("arn:aws:iam::111122223333:workload-identity-provider/other")},
		}
		assert.EqualError(t, validateCreateInput(desired), "templateDefinition.replacementValues.WorkloadIdentityProviderArn conflicts with workloadIdentityProviderRef")
	})
}

func TestSetDefinitionCreateOutput(t *testing.T) {
	desired := definitionResource()
	created := desired.ko.DeepCopy()
	setDefinitionCreateOutput(desired, &svcsdk.CreateWorkloadIdentityTemplateOutput{
		Description: aws.String("rendered description"),
	}, created)
	assert.Equal(t, "rendered description", aws.ToString(created.Spec.Description))

	arn := ackv1alpha1.AWSResourceName(testARN)
	desired.ko.Status.ACKResourceMetadata = &ackv1alpha1.ResourceMetadata{ARN: &arn}
	created.Spec.Description = aws.String("current description")
	setDefinitionCreateOutput(desired, &svcsdk.CreateWorkloadIdentityTemplateOutput{
		Description: aws.String("create response"),
	}, created)
	assert.Equal(t, "current description", aws.ToString(created.Spec.Description))
}

func TestCustomUpdateRejectsImmutableDeltaBeforeWrites(t *testing.T) {
	delta := ackcompare.NewDelta()
	delta.Add("Spec.Tags", []*svcapitypes.Tag{tag("k1", "mixed")}, nil)
	delta.Add("Spec.PathPrefix", nil, aws.String("current"))
	fake := &fakeIAM{}
	_, err := newTestManager(fake).customUpdateWorkloadIdentityTemplate(
		context.Background(), template(nil, tag("k1", "mixed")), template(nil), delta,
	)
	assert.EqualError(t, err, "immutable fields cannot be changed: [spec.pathPrefix]")
	assert.Empty(t, fake.actions)
}

func TestCustomUpdateAllowsResourceScopeLateInitialization(t *testing.T) {
	delta := ackcompare.NewDelta()
	delta.Add("Spec.ResourceScope", nil, aws.String("ACCOUNT"))
	desired := template(nil)
	latest := template(nil)
	latest.ko.Spec.ResourceScope = aws.String("ACCOUNT")

	updated, err := newTestManager(&fakeIAM{}).customUpdateWorkloadIdentityTemplate(
		context.Background(), desired, latest, delta,
	)
	require.NoError(t, err)
	assert.Nil(t, updated.ko.Spec.ResourceScope)
}
