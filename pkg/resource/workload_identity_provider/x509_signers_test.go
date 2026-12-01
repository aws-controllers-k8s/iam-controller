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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"testing"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/iam"
	smithy "github.com/aws/smithy-go"
	smithycbor "github.com/aws/smithy-go/encoding/cbor"
	"github.com/stretchr/testify/assert"

	svcapitypes "github.com/aws-controllers-k8s/iam-controller/apis/v1alpha1"
	"github.com/stretchr/testify/require"
)

var (
	caA  = caKey{"111122223333", "rsa-a"}  // RSA_2048
	caX  = caKey{"111122223333", "rsa-x"}  // RSA_2048
	caR  = caKey{"111122223333", "rsa-r"}  // RSA_2048
	caE  = caKey{"111122223333", "ec-e"}   // EC_prime256v1
	caZ  = caKey{"111122223333", "ec-z"}   // EC_prime256v1
	caB4 = caKey{"111122223333", "rsa-b4"} // RSA_4096
	caU  = caKey{"444455556666", "unknown"}

	testAlgo = map[caKey]string{
		caA: "RSA_2048", caX: "RSA_2048", caR: "RSA_2048",
		caE: "EC_prime256v1", caZ: "EC_prime256v1",
		caB4: "RSA_4096",
	}
)

func entry(ca caKey, status string, ending bool) signerEntry {
	return signerEntry{ca: ca, status: status, endIsPending: ending}
}

func TestPlanX509Signers(t *testing.T) {
	tests := []struct {
		name      string
		spec      []caKey
		enabled   bool
		entries   []signerEntry
		want      x509Plan
		needsSync bool
		blocked   int
	}{{
		name:      "first signer is created",
		spec:      []caKey{caA},
		enabled:   true,
		want:      x509Plan{creates: []caKey{caA}},
		needsSync: true,
	}, {
		name:    "steady state makes no calls",
		spec:    []caKey{caA},
		enabled: true,
		entries: []signerEntry{entry(caA, signerStatusActive, false)},
	}, {
		name:    "attached signer waiting to start makes no calls",
		spec:    []caKey{caA},
		enabled: true,
		entries: []signerEntry{entry(caA, signerStatusInTransition, false)},
	}, {
		name:      "spec CA change in the same slot rotates",
		spec:      []caKey{caX},
		enabled:   true,
		entries:   []signerEntry{entry(caA, signerStatusActive, false)},
		want:      x509Plan{updates: []caKey{caX}},
		needsSync: true,
	}, {
		name:    "rotation already handing over makes no calls",
		spec:    []caKey{caX},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusActive, true),
			entry(caX, signerStatusInTransition, false),
		},
	}, {
		name:    "out-of-band rotation that has not handed over is cancelled",
		spec:    []caKey{caA},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusActive, true),
			entry(caX, signerStatusInTransition, false),
		},
		want:      x509Plan{updates: []caKey{caA}},
		needsSync: true,
	}, {
		name:    "out-of-band rotation that has handed over is rotated back",
		spec:    []caKey{caA},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusValidating, true),
			entry(caX, signerStatusActive, false),
		},
		want:      x509Plan{updates: []caKey{caA}},
		needsSync: true,
	}, {
		name:      "CA with a new key algorithm adds a slot",
		spec:      []caKey{caA, caE},
		enabled:   true,
		entries:   []signerEntry{entry(caA, signerStatusActive, false)},
		want:      x509Plan{creates: []caKey{caE}},
		needsSync: true,
	}, {
		name:      "RSA_4096 is a separate slot from RSA_2048",
		spec:      []caKey{caA, caB4},
		enabled:   true,
		entries:   []signerEntry{entry(caA, signerStatusActive, false)},
		want:      x509Plan{creates: []caKey{caB4}},
		needsSync: true,
	}, {
		name:    "slot outside the spec is not removed while signing is enabled",
		spec:    []caKey{caA},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusActive, false),
			entry(caZ, signerStatusActive, false),
		},
		needsSync: true,
		blocked:   1,
	}, {
		name:    "attached CA whose key algorithm is unknown is not removed",
		spec:    []caKey{caA},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusActive, false),
			entry(caU, signerStatusActive, false),
		},
		needsSync: true,
		blocked:   1,
	}, {
		name:    "disabling stops signing and deletes signers outside the spec",
		spec:    []caKey{caA},
		enabled: false,
		entries: []signerEntry{
			entry(caA, signerStatusActive, false),
			entry(caZ, signerStatusActive, false),
		},
		want:      x509Plan{disable: true, deletes: []caKey{caZ}},
		needsSync: true,
	}, {
		name:    "disabled provider deletes VALIDATING entries outside the spec",
		spec:    []caKey{caA},
		enabled: false,
		entries: []signerEntry{
			entry(caA, signerStatusValidating, true),
			entry(caZ, signerStatusValidating, true),
		},
		want:      x509Plan{deletes: []caKey{caZ}},
		needsSync: true,
	}, {
		name:    "disabled provider deletes retired entries outside the spec",
		spec:    []caKey{caA},
		enabled: false,
		entries: []signerEntry{
			entry(caA, signerStatusValidating, true),
			entry(caZ, signerStatusInactive, true),
		},
		want:      x509Plan{deletes: []caKey{caZ}},
		needsSync: true,
	}, {
		name:    "disabled provider in steady state makes no calls",
		spec:    []caKey{caA},
		enabled: false,
		entries: []signerEntry{entry(caA, signerStatusValidating, true)},
	}, {
		name:    "re-enabling removes slots outside the spec before Enable",
		spec:    []caKey{caA},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusValidating, true),
			entry(caZ, signerStatusValidating, true),
		},
		want:      x509Plan{deletes: []caKey{caZ}, enable: true},
		needsSync: true,
	}, {
		name:    "slot holding only retired entries is cleared and refilled",
		spec:    []caKey{caA, caE},
		enabled: true,
		entries: []signerEntry{
			entry(caE, signerStatusActive, false),
			entry(caR, signerStatusInactive, true),
		},
		want:      x509Plan{deletes: []caKey{caR}, creates: []caKey{caA}},
		needsSync: true,
	}, {
		name:    "slot with a stopped spec entry is rotated back in",
		spec:    []caKey{caA, caE},
		enabled: true,
		entries: []signerEntry{
			entry(caE, signerStatusActive, false),
			entry(caA, signerStatusValidating, true),
		},
		want:      x509Plan{updates: []caKey{caA}},
		needsSync: true,
	}, {
		name:    "retired rotation history is deleted",
		spec:    []caKey{caX},
		enabled: true,
		entries: []signerEntry{
			entry(caX, signerStatusActive, false),
			entry(caA, signerStatusInactive, true),
		},
		want:      x509Plan{deletes: []caKey{caA}},
		needsSync: true,
	}, {
		name:      "nothing in use and the spec entry is INACTIVE: delete and recreate",
		spec:      []caKey{caA},
		enabled:   true,
		entries:   []signerEntry{entry(caA, signerStatusInactive, true)},
		want:      x509Plan{deletes: []caKey{caA}, creates: []caKey{caA}},
		needsSync: true,
	}, {
		name:    "nothing in use: Enable resumes VALIDATING, INACTIVE waits",
		spec:    []caKey{caA, caE},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusValidating, true),
			entry(caE, signerStatusInactive, true),
		},
		want:      x509Plan{enable: true},
		needsSync: true,
	}, {
		name:      "nothing in use: INACTIVE entry of another CA in a wanted slot is replaced",
		spec:      []caKey{caA},
		enabled:   true,
		entries:   []signerEntry{entry(caR, signerStatusInactive, true)},
		want:      x509Plan{deletes: []caKey{caR}, creates: []caKey{caA}},
		needsSync: true,
	}, {
		// Same rule as the disabled path: entries outside the spec go before
		// Enable, even in a slot the spec still wants. The spec CA is
		// created on the next pass.
		name:    "nothing in use: entry outside the spec in a wanted slot is deleted before Enable",
		spec:    []caKey{caX, caE},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusValidating, true),
			entry(caE, signerStatusValidating, true),
		},
		want:      x509Plan{deletes: []caKey{caA}, enable: true},
		needsSync: true,
	}, {
		name:    "attached CA whose key algorithm is unknown stops creates",
		spec:    []caKey{caA, caE},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusActive, false),
			entry(caU, signerStatusActive, false),
		},
		needsSync: true,
		blocked:   1,
	}, {
		name:    "attached CA whose key algorithm is unknown stops rotations",
		spec:    []caKey{caX},
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusActive, false),
			entry(caU, signerStatusActive, false),
		},
		needsSync: true,
		blocked:   1,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planX509Signers(tc.spec, tc.enabled, tc.entries, testAlgo)
			require.NoError(t, err)
			assert.Len(t, got.blocked, tc.blocked)
			got.blocked = nil
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.needsSync, x509NeedsSync(tc.spec, tc.enabled, tc.entries))
		})
	}
}

func TestPlanX509SignersRejectsTwoCAsInOneSlot(t *testing.T) {
	_, err := planX509Signers([]caKey{caA, caX}, true, nil, testAlgo)
	var terminal *ackerr.TerminalError
	assert.ErrorAs(t, err, &terminal)
}

func TestPlanX509SignersNeedsSpecAlgorithm(t *testing.T) {
	_, err := planX509Signers([]caKey{caU}, true, nil, testAlgo)
	require.Error(t, err)
}

func TestCustomPreCompareFlagsInvalidEntries(t *testing.T) {
	tests := []struct {
		name  string
		entry *svcapitypes.WorkloadIdentityX509Signer
	}{
		{"empty entry", &svcapitypes.WorkloadIdentityX509Signer{}},
		{"non-PCA ARN", &svcapitypes.WorkloadIdentityX509Signer{
			CertificateAuthorityARN: strPtr("arn:aws:kms:us-east-1:111122223333:key/abc"),
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
			setSigners(a, []*svcapitypes.WorkloadIdentityX509Signer{tc.entry})
			b := &resource{ko: a.ko.DeepCopy()}
			delta := ackcompare.NewDelta()
			customPreCompare(delta, a, b)
			assert.True(t, delta.DifferentAt("Spec.OutboundSignerConfig"),
				"an invalid entry must reach syncX509Signers, which reports it")
		})
	}
}

func TestRetryableSignerError(t *testing.T) {
	for _, code := range []string{"InvalidInput", "EntityAlreadyExists"} {
		apiErr := &smithy.GenericAPIError{Code: code, Message: "fake"}
		wrapped := fmt.Errorf("operation error IAM: CreateWorkloadIdentityProviderOutboundSigner: %w", apiErr)
		got := retryableSignerError(wrapped)
		var asAPI smithy.APIError
		assert.False(t, errors.As(got, &asAPI), "the runtime must not see a %s API error", code)
		// The operation prefix stays, so the condition says which call failed.
		assert.Equal(t, wrapped.Error(), got.Error())
	}

	other := &smithy.GenericAPIError{Code: "LimitExceeded"}
	assert.Same(t, error(other), retryableSignerError(other))
	assert.Nil(t, retryableSignerError(nil))
}

func TestIAMSigningRegion(t *testing.T) {
	tests := []struct {
		name         string
		region       string
		baseEndpoint *string
		fips         bool
		want         string
	}{
		{name: "commercial region signs in us-east-1", region: "us-west-2", want: "us-east-1"},
		{name: "aws-global signs in us-east-1", region: "aws-global", want: "us-east-1"},
		{name: "commercial FIPS signs in us-east-1", region: "us-west-2", fips: true, want: "us-east-1"},
		{name: "China signs in cn-north-1", region: "cn-northwest-1", want: "cn-north-1"},
		{name: "GovCloud signs in us-gov-west-1", region: "us-gov-east-1", want: "us-gov-west-1"},
		{name: "custom endpoint falls back to client region", region: "eu-west-1",
			baseEndpoint: strPtr("https://iam.example.com"), want: "eu-west-1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := svcsdk.New(svcsdk.Options{Region: tc.region, BaseEndpoint: tc.baseEndpoint}, func(o *svcsdk.Options) {
				if tc.fips {
					o.EndpointOptions.UseFIPSEndpoint = aws.FIPSEndpointStateEnabled
				}
			})
			assert.Equal(t, tc.want, iamSigningRegion(context.Background(), client.Options()))
		})
	}
}

func TestSpecCAsDefaultsAccountAndKeepsDelays(t *testing.T) {
	r := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
	setSigners(r, []*svcapitypes.WorkloadIdentityX509Signer{
		{CertificateAuthorityID: strPtr("rsa-a"), SigningDelayInHours: int64Ptr(2)},
		{CertificateAuthorityID: strPtr("ec-e"), AccountID: strPtr("444455556666")},
		{AccountID: strPtr("111122223333")}, // no CA ID: skipped
	})
	keys, delays := specCAs(r, "111122223333")
	assert.Equal(t, []caKey{{"111122223333", "rsa-a"}, {"444455556666", "ec-e"}}, keys)
	assert.Equal(t, int64Ptr(2), delays[caKey{"111122223333", "rsa-a"}])
	assert.Nil(t, delays[caKey{"444455556666", "ec-e"}])

	// Before the provider's account is known, entries without an account wait.
	keys, _ = specCAs(r, "")
	assert.Equal(t, []caKey{{"444455556666", "ec-e"}}, keys)
}

func TestResolveCA(t *testing.T) {
	const caARN = "arn:aws:acm-pca:us-east-1:444455556666:certificate-authority/rsa-a"
	tests := []struct {
		name    string
		ca      svcapitypes.WorkloadIdentityX509Signer
		want    caKey
		region  string
		wantErr string
	}{
		{name: "ID with default account",
			ca: svcapitypes.WorkloadIdentityX509Signer{CertificateAuthorityID: strPtr("rsa-a")}, want: caKey{"111122223333", "rsa-a"}},
		{name: "ID with explicit account",
			ca:   svcapitypes.WorkloadIdentityX509Signer{CertificateAuthorityID: strPtr("rsa-a"), AccountID: strPtr("444455556666")},
			want: caKey{"444455556666", "rsa-a"}},
		{name: "ARN sets account and ID",
			ca: svcapitypes.WorkloadIdentityX509Signer{CertificateAuthorityARN: strPtr(caARN)}, want: caKey{"444455556666", "rsa-a"}, region: "us-east-1"},
		{name: "ARN with matching ID and account",
			ca:   svcapitypes.WorkloadIdentityX509Signer{CertificateAuthorityARN: strPtr(caARN), CertificateAuthorityID: strPtr("rsa-a"), AccountID: strPtr("444455556666")},
			want: caKey{"444455556666", "rsa-a"}, region: "us-east-1"},
		{name: "ARN conflicting with ID",
			ca:      svcapitypes.WorkloadIdentityX509Signer{CertificateAuthorityARN: strPtr(caARN), CertificateAuthorityID: strPtr("other")},
			wantErr: "conflicts"},
		{name: "ARN conflicting with account",
			ca:      svcapitypes.WorkloadIdentityX509Signer{CertificateAuthorityARN: strPtr(caARN), AccountID: strPtr("111122223333")},
			wantErr: "conflicts"},
		{name: "non-PCA ARN",
			ca:      svcapitypes.WorkloadIdentityX509Signer{CertificateAuthorityARN: strPtr("arn:aws:kms:us-east-1:444455556666:key/abc")},
			wantErr: "not an AWS Private CA"},
		{name: "nothing set",
			ca: svcapitypes.WorkloadIdentityX509Signer{AccountID: strPtr("111122223333")}, wantErr: "needs certificateAuthorityID"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, region, err := resolveCA(&tc.ca, "111122223333")
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.region, region)
		})
	}
}

func TestValidateX509SignersAcceptsAnyRegion(t *testing.T) {
	r := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
	setSigners(r, []*svcapitypes.WorkloadIdentityX509Signer{
		{CertificateAuthorityARN: strPtr("arn:aws:acm-pca:us-west-2:444455556666:certificate-authority/rsa-a")},
	})
	assert.NoError(t, validateX509Signers(r, "111122223333"))

	setSigners(r, append(specX509Signers(r),
		&svcapitypes.WorkloadIdentityX509Signer{CertificateAuthorityARN: strPtr("arn:aws:kms:us-east-1:444455556666:key/abc")}))
	var terminal *ackerr.TerminalError
	require.ErrorAs(t, validateX509Signers(r, "111122223333"), &terminal)
}

func TestSpecRegionsUsesARNRegion(t *testing.T) {
	r := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
	setSigners(r, []*svcapitypes.WorkloadIdentityX509Signer{
		{CertificateAuthorityARN: strPtr("arn:aws:acm-pca:us-west-2:444455556666:certificate-authority/rsa-a")},
		{CertificateAuthorityID: strPtr("ec-e")},
	})
	// The replica ARN keeps the signer key of its primary; only the
	// Describe region changes. ID-only entries fall back to IAM's region.
	assert.Equal(t, map[caKey]string{{"444455556666", "rsa-a"}: "us-west-2"}, specRegions(r, "111122223333"))
}

func TestOwnerAccount(t *testing.T) {
	acct := ackv1alpha1.AWSAccountID("111122223333")
	withOwner := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
	withOwner.ko.Status.ACKResourceMetadata = &ackv1alpha1.ResourceMetadata{OwnerAccountID: &acct}
	empty := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
	assert.Equal(t, "111122223333", ownerAccount(withOwner))
	assert.Equal(t, "", ownerAccount(empty))
	assert.Equal(t, "", ownerAccount(nil))
}

func TestEnableDelayUsesLargest(t *testing.T) {
	assert.Nil(t, enableDelay(map[caKey]*int64{caA: nil}))
	assert.Equal(t, int64Ptr(6), enableDelay(map[caKey]*int64{caA: int64Ptr(2), caE: int64Ptr(6), caB4: nil}))
}

func int64Ptr(v int64) *int64 { return &v }

func strPtr(s string) *string { return &s }

func setSigners(r *resource, signers []*svcapitypes.WorkloadIdentityX509Signer) {
	if r.ko.Spec.OutboundSignerConfig == nil {
		r.ko.Spec.OutboundSignerConfig = &svcapitypes.WorkloadIdentityOutboundSignerConfig{}
	}
	if r.ko.Spec.OutboundSignerConfig.X509 == nil {
		r.ko.Spec.OutboundSignerConfig.X509 = &svcapitypes.WorkloadIdentityX509SignerConfig{}
	}
	r.ko.Spec.OutboundSignerConfig.X509.Signers = signers
}

func TestPlanX509Toggle(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
		entries []signerEntry
		want    x509Plan
	}{{
		name:    "disabling stops signing and deletes nothing",
		enabled: false,
		entries: []signerEntry{
			entry(caA, signerStatusActive, false),
			entry(caE, signerStatusActive, false),
		},
		want: x509Plan{disable: true},
	}, {
		name:    "disabled provider in steady state makes no calls",
		enabled: false,
		entries: []signerEntry{entry(caA, signerStatusValidating, true)},
	}, {
		name:    "re-enabling resumes stopped entries",
		enabled: true,
		entries: []signerEntry{
			entry(caA, signerStatusValidating, true),
			entry(caR, signerStatusInactive, true),
		},
		want: x509Plan{enable: true},
	}, {
		name:    "enabled provider in steady state makes no calls",
		enabled: true,
		entries: []signerEntry{entry(caA, signerStatusActive, false)},
	}, {
		name:    "only retired entries: Enable has nothing to resume",
		enabled: true,
		entries: []signerEntry{entry(caA, signerStatusInactive, true)},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, planX509Toggle(tc.enabled, tc.entries))
		})
	}
}

func x509Provider(enabled *bool, signers []*svcapitypes.WorkloadIdentityX509Signer, entries ...*svcapitypes.WorkloadIdentityX509OutboundSignerDetail) *resource {
	r := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
	r.ko.Spec.OutboundSignerConfig = &svcapitypes.WorkloadIdentityOutboundSignerConfig{
		X509: &svcapitypes.WorkloadIdentityX509SignerConfig{Enabled: enabled, Signers: signers},
	}
	if len(entries) > 0 {
		r.ko.Status.OutboundSigners = &svcapitypes.WorkloadIdentityOutboundSigners{X509: entries}
	}
	return r
}

func signerDetail(ca caKey, status string) *svcapitypes.WorkloadIdentityX509OutboundSignerDetail {
	return &svcapitypes.WorkloadIdentityX509OutboundSignerDetail{
		Configuration: &svcapitypes.WorkloadIdentityPrivateCa{AccountID: strPtr(ca.account), CertificateAuthorityID: strPtr(ca.id)},
		Status:        strPtr(status),
	}
}

func TestCustomPreCompareUnsetSignersOnlyToggles(t *testing.T) {
	attached := []*svcapitypes.WorkloadIdentityX509OutboundSignerDetail{
		signerDetail(caA, signerStatusActive), signerDetail(caE, signerStatusActive),
	}
	differs := func(desired, latest *resource) bool {
		delta := ackcompare.NewDelta()
		customPreCompare(delta, desired, latest)
		return delta.DifferentAt("Spec.OutboundSignerConfig")
	}

	// Enabled with signers unset: the attached signers are left alone.
	latest := x509Provider(aws.Bool(true), nil, attached...)
	assert.False(t, differs(latest, latest))
	// Disabling with signers unset only needs Disable.
	assert.True(t, differs(x509Provider(aws.Bool(false), nil), latest))
	// An empty list is managed: every attached signer is outside the spec.
	assert.True(t, differs(x509Provider(aws.Bool(true), []*svcapitypes.WorkloadIdentityX509Signer{}), latest))
}

func TestValidateX509SignersRejectsDuplicateCA(t *testing.T) {
	r := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
	setSigners(r, []*svcapitypes.WorkloadIdentityX509Signer{
		{CertificateAuthorityID: strPtr("rsa-a")},
		{CertificateAuthorityARN: strPtr("arn:aws:acm-pca:us-east-1:111122223333:certificate-authority/rsa-a")},
	})
	err := validateX509Signers(r, "111122223333")
	var terminal *ackerr.TerminalError
	require.ErrorAs(t, err, &terminal)
	assert.Contains(t, err.Error(), "entries 0 and 1 both name certificate authority 111122223333/rsa-a")
}

func TestValidateX509SignersRejectsDelayAboveInt32(t *testing.T) {
	r := &resource{ko: &svcapitypes.WorkloadIdentityProvider{}}
	setSigners(r, []*svcapitypes.WorkloadIdentityX509Signer{
		{CertificateAuthorityID: strPtr("rsa-a"), SigningDelayInHours: int64Ptr(math.MaxInt32 + 1)},
	})
	var terminal *ackerr.TerminalError
	require.ErrorAs(t, validateX509Signers(r, "111122223333"), &terminal)

	setSigners(r, []*svcapitypes.WorkloadIdentityX509Signer{
		{CertificateAuthorityID: strPtr("rsa-a"), SigningDelayInHours: int64Ptr(math.MaxInt32)},
	})
	assert.NoError(t, validateX509Signers(r, "111122223333"))
}

// fakePCA answers every Private CA request with a ResourceNotFoundException.
type fakePCA struct{}

func (fakePCA) Do(req *http.Request) (*http.Response, error) {
	body := smithycbor.Encode(smithycbor.Map{
		"__type":  smithycbor.String("ResourceNotFoundException"),
		"message": smithycbor.String("not found"),
	})
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header: http.Header{
			"Content-Type":    []string{"application/cbor"},
			"Smithy-Protocol": []string{"rpc-v2-cbor"},
		},
		Body:    io.NopCloser(bytes.NewReader(body)),
		Request: req,
	}, nil
}

func TestDescribeKeyAlgorithmNotFoundIsRetryable(t *testing.T) {
	rm := &resourceManager{
		metrics:      ackmetrics.NewMetrics("iam"),
		awsPartition: "aws",
		clientcfg: aws.Config{
			Region:      "us-east-1",
			Credentials: aws.AnonymousCredentials{},
			HTTPClient:  fakePCA{},
			Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
		},
	}
	_, err := rm.describeKeyAlgorithm(context.Background(), caA, "us-east-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "certificate-authority/rsa-a not found")
	var terminal *ackerr.TerminalError
	assert.False(t, errors.As(err, &terminal), "a missing CA may still be created, so the error must be retried")
}
