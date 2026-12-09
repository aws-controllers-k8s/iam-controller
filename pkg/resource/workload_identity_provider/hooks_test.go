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
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerrors "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svcapitypes "github.com/aws-controllers-k8s/iam-controller/apis/v1alpha1"
)

const testARN = "arn:aws:iam::111122223333:workload-identity-provider/example"

// fakeIAM records the query Action of every request and answers with the
// awsQuery result body configured for that action.
type fakeIAM struct {
	actions []string
	results map[string]string
	// errors maps an action to the IAM error code it fails with.
	errors map[string]string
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

	if code, ok := c.errors[action]; ok {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"text/xml"}},
			Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
				`<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><Error><Type>Sender</Type><Code>%s</Code><Message>fake %s failure</Message></Error><RequestId>test</RequestId></ErrorResponse>`,
				code, action,
			))),
			Request: req,
		}, nil
	}

	respBody := fmt.Sprintf(
		`<%[1]sResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><%[1]sResult>%[2]s</%[1]sResult><ResponseMetadata><RequestId>test</RequestId></ResponseMetadata></%[1]sResponse>`,
		action, c.results[action],
	)
	return &http.Response{
		StatusCode: http.StatusOK,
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

func provider(scope string, policy *string, tags ...*svcapitypes.Tag) *resource {
	arn := ackv1alpha1.AWSResourceName(testARN)
	return &resource{ko: &svcapitypes.WorkloadIdentityProvider{
		Spec: svcapitypes.WorkloadIdentityProviderSpec{
			ResourceScope:  aws.String(scope),
			PolicyDocument: policy,
			Tags:           tags,
		},
		Status: svcapitypes.WorkloadIdentityProviderStatus{
			ACKResourceMetadata: &ackv1alpha1.ResourceMetadata{ARN: &arn},
		},
	}}
}

func tag(k, v string) *svcapitypes.Tag {
	return &svcapitypes.Tag{Key: aws.String(k), Value: aws.String(v)}
}

func TestCustomUpdateRejectsImmutableDifferencesBeforeMutableWrites(t *testing.T) {
	fake := &fakeIAM{}
	delta := ackcompare.NewDelta()
	delta.Add("Spec.Tags", nil, nil)
	delta.Add("Spec.Description", nil, nil)

	_, err := newTestManager(fake).customUpdateWorkloadIdentityProvider(
		context.Background(),
		provider("ACCOUNT", nil, tag("a", "2")),
		provider("ACCOUNT", nil, tag("a", "1")),
		delta,
	)
	var terminalErr *ackerrors.TerminalError
	require.ErrorAs(t, err, &terminalErr)
	assert.Contains(t, terminalErr.Error(), "spec.description")
	assert.Empty(t, fake.actions, "mutable fields must not be partially applied")
}

func TestCustomUpdateAllowsX509SignerDifferences(t *testing.T) {
	fake := &fakeIAM{}
	desired := provider("ACCOUNT", nil)
	desired.ko.Spec.OutboundSignerConfig = &svcapitypes.WorkloadIdentityOutboundSignerConfig{
		X509: &svcapitypes.WorkloadIdentityX509SignerConfig{Enabled: aws.Bool(false)},
	}
	delta := ackcompare.NewDelta()
	delta.Add("Spec.OutboundSignerConfig", nil, nil)

	_, err := newTestManager(fake).customUpdateWorkloadIdentityProvider(
		context.Background(), desired, provider("ACCOUNT", nil), delta,
	)
	var terminalErr *ackerrors.TerminalError
	assert.False(t, errors.As(err, &terminalErr), "X.509 signers are mutable: %v", err)
}

func TestCustomUpdateAllowsRemovedDefaultedScope(t *testing.T) {
	fake := &fakeIAM{}
	desired := provider("ACCOUNT", nil)
	desired.ko.Spec.ResourceScope = nil
	delta := ackcompare.NewDelta()
	delta.Add("Spec.ResourceScope", nil, aws.String("ACCOUNT"))

	updated, err := newTestManager(fake).customUpdateWorkloadIdentityProvider(
		context.Background(), desired, provider("ACCOUNT", nil), delta,
	)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Empty(t, fake.actions)
}

func TestSyncTags(t *testing.T) {
	tests := []struct {
		name    string
		latest  []*svcapitypes.Tag
		desired []*svcapitypes.Tag
		want    []string
	}{
		{"no change", []*svcapitypes.Tag{tag("a", "1")}, []*svcapitypes.Tag{tag("a", "1")}, nil},
		{"add", nil, []*svcapitypes.Tag{tag("a", "1")}, []string{"TagWorkloadIdentityProvider"}},
		{"remove", []*svcapitypes.Tag{tag("a", "1")}, nil, []string{"UntagWorkloadIdentityProvider"}},
		{"changed value is a tag only", []*svcapitypes.Tag{tag("a", "1")}, []*svcapitypes.Tag{tag("a", "2")}, []string{"TagWorkloadIdentityProvider"}},
		{
			"add and remove tags before untagging",
			[]*svcapitypes.Tag{tag("old", "1")},
			[]*svcapitypes.Tag{tag("new", "1")},
			[]string{"TagWorkloadIdentityProvider", "UntagWorkloadIdentityProvider"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeIAM{}
			err := newTestManager(fake).syncTags(context.Background(),
				provider("ACCOUNT", nil, tc.desired...), provider("ACCOUNT", nil, tc.latest...))
			require.NoError(t, err)
			assert.Equal(t, tc.want, fake.actions)
		})
	}
}

func TestSyncResourcePolicy(t *testing.T) {
	fake := &fakeIAM{}
	require.NoError(t, newTestManager(fake).syncResourcePolicy(context.Background(),
		provider("ORGANIZATION", aws.String(`{"Version":"2012-10-17","Statement":[]}`))))
	assert.Equal(t, []string{"PutWorkloadIdentityProviderResourcePolicy"}, fake.actions)

	fake = &fakeIAM{}
	require.NoError(t, newTestManager(fake).syncResourcePolicy(context.Background(),
		provider("ORGANIZATION", nil)))
	assert.Equal(t, []string{"DeleteWorkloadIdentityProviderResourcePolicy"}, fake.actions)
}

func TestGetResourcePolicy(t *testing.T) {
	fake := &fakeIAM{}
	policy, err := newTestManager(fake).getResourcePolicy(context.Background(), provider("ACCOUNT", nil))
	require.NoError(t, err)
	assert.Nil(t, policy)
	assert.Empty(t, fake.actions, "ACCOUNT providers cannot have a resource policy")

	// IAM returns the policy as plain JSON. A '+' must come back unchanged,
	// which URL-decoding would turn into a space.
	doc := `{"Version":"2012-10-17","Statement":[{"Sid":"a+b","Effect":"Allow"}]}`
	fake = &fakeIAM{results: map[string]string{
		"GetWorkloadIdentityProviderResourcePolicy": "<Arn>" + testARN + "</Arn><PolicyDocument>" + doc + "</PolicyDocument>",
	}}
	policy, err = newTestManager(fake).getResourcePolicy(context.Background(), provider("ORGANIZATION", nil))
	require.NoError(t, err)
	require.NotNil(t, policy)
	assert.Equal(t, doc, *policy, "the document is returned as IAM sent it")
	assert.Equal(t, []string{"GetWorkloadIdentityProviderResourcePolicy"}, fake.actions)
}

// An InvalidInput from deleting a signer right after Disable must not leave
// the provider's deletion terminal.
func TestDeleteRetriesInvalidInputFromSignerRemoval(t *testing.T) {
	fake := &fakeIAM{
		results: map[string]string{
			"ListWorkloadIdentityProviderOutboundSigners": `<OutboundSigners><member>` +
				`<SignerType>X509</SignerType>` +
				`<Configuration><X509><CertificateAuthorityId>rsa-a</CertificateAuthorityId><AccountId>111122223333</AccountId></X509></Configuration>` +
				`<Status>ACTIVE</Status>` +
				`</member></OutboundSigners>`,
		},
		errors: map[string]string{"DeleteWorkloadIdentityProviderOutboundSigner": "InvalidInput"},
	}
	rm := newTestManager(fake)
	_, err := rm.sdkDelete(context.Background(), provider("ACCOUNT", nil))
	require.Error(t, err)
	assert.Equal(t, []string{
		"ListWorkloadIdentityProviderOutboundSigners",
		"DisableWorkloadIdentityProviderOutboundSigner",
		"DeleteWorkloadIdentityProviderOutboundSigner",
	}, fake.actions)
	assert.False(t, rm.terminalAWSError(err), "deletion must be retried: %v", err)
	var terminalErr *ackerrors.TerminalError
	assert.False(t, errors.As(err, &terminalErr))
	assert.Contains(t, err.Error(), "DeleteWorkloadIdentityProviderOutboundSigner",
		"the error names the signer call that failed")
}

func TestDeleteRequeuesForReadOneVerification(t *testing.T) {
	fake := &fakeIAM{results: map[string]string{
		"DeleteWorkloadIdentityProvider": "<DeletionTaskId>task-1</DeletionTaskId>",
	}}
	latest, err := newTestManager(fake).sdkDelete(
		context.Background(), provider("ACCOUNT", nil),
	)
	var requeue *ackrequeue.RequeueNeededAfter
	require.ErrorAs(t, err, &requeue)
	require.NotNil(t, latest)
	// The pre-delete hook lists X.509 signers first; there are none to remove.
	assert.Equal(t, []string{"ListWorkloadIdentityProviderOutboundSigners", "DeleteWorkloadIdentityProvider"}, fake.actions)
}
