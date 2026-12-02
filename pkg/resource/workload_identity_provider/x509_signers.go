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

// X.509 outbound signers.
//
// IAM groups X.509 signers into slots by the CA's exact key algorithm. Create
// fills an empty slot, Update rotates within a slot, and Enable/Disable act on
// every slot at once. A signer can only be deleted once it has stopped
// signing, and any entry, retired ones included, blocks deleting the
// provider. Get and List return no key algorithm for X.509 entries, so the
// controller reads it from AWS Private CA on reconciles that change
// signers.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	acmpca "github.com/aws/aws-sdk-go-v2/service/acmpca"
	acmpcatypes "github.com/aws/aws-sdk-go-v2/service/acmpca/types"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/iam"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	smithy "github.com/aws/smithy-go"
	smithyauth "github.com/aws/smithy-go/auth"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	svcapitypes "github.com/aws-controllers-k8s/iam-controller/apis/v1alpha1"
)

const (
	signerStatusActive       = "ACTIVE"
	signerStatusInTransition = "IN_TRANSITION"
	signerStatusValidating   = "VALIDATING"
	signerStatusInactive     = "INACTIVE"
)

// caKey identifies an X.509 signer entry. IAM attaches a CA to a provider in
// at most one slot, so the CA alone identifies an entry.
type caKey struct {
	account string
	id      string
}

func (k caKey) String() string { return k.account + "/" + k.id }

// signerEntry is one X.509 entry as ListWorkloadIdentityProviderOutboundSigners
// reports it.
type signerEntry struct {
	ca           caKey
	status       string
	endIsPending bool // EndSigningTime is set: the entry is being rotated out or has stopped
}

func (e signerEntry) inUse() bool {
	return e.status == signerStatusActive || e.status == signerStatusInTransition
}

// x509Managed reports whether the spec manages X.509 signers. A provider
// whose spec sets neither field leaves its signers alone.
func x509Managed(r *resource) bool {
	c := specX509(r)
	return c != nil && (c.Signers != nil || c.Enabled != nil)
}

// specX509 returns spec.outboundSignerConfig.x509, or nil.
func specX509(r *resource) *svcapitypes.WorkloadIdentityX509SignerConfig {
	if r == nil || r.ko.Spec.OutboundSignerConfig == nil {
		return nil
	}
	return r.ko.Spec.OutboundSignerConfig.X509
}

// specX509Signers returns spec.outboundSignerConfig.x509.signers, or nil.
func specX509Signers(r *resource) []*svcapitypes.WorkloadIdentityX509Signer {
	if c := specX509(r); c != nil {
		return c.Signers
	}
	return nil
}

func x509Enabled(r *resource) bool {
	c := specX509(r)
	return c == nil || c.Enabled == nil || *c.Enabled
}

// ownerAccount returns the provider's account as recorded in its status.
// customPreCompare has no resourceManager, so it reads the account from
// latest, where sdkFind sets it to rm.awsAccountID.
func ownerAccount(r *resource) string {
	if r == nil || r.ko.Status.ACKResourceMetadata == nil ||
		r.ko.Status.ACKResourceMetadata.OwnerAccountID == nil {
		return ""
	}
	return string(*r.ko.Status.ACKResourceMetadata.OwnerAccountID)
}

// specCAs returns the spec's certificate authorities and each one's signing
// delay. An entry names its CA by certificateAuthorityARN (set directly or
// resolved from certificateAuthorityRef) or by certificateAuthorityID, whose
// accountID defaults to defaultAccount, the provider's account. IAM always
// takes an account, so the controller fills it in. Entries that are invalid
// (see validateX509Signers) or whose account is not known yet are skipped.
func specCAs(r *resource, defaultAccount string) ([]caKey, map[caKey]*int64) {
	keys := make([]caKey, 0, len(specX509Signers(r)))
	delays := map[caKey]*int64{}
	for _, ca := range specX509Signers(r) {
		k, _, err := resolveCA(ca, defaultAccount)
		if err != nil || k.account == "" {
			continue
		}
		keys = append(keys, k)
		delays[k] = ca.SigningDelayInHours
	}
	return keys, delays
}

// resolveCA returns the CA an x509.signers entry names, and the region its
// ARN names ("" when named by ID).
func resolveCA(ca *svcapitypes.WorkloadIdentityX509Signer, defaultAccount string) (caKey, string, error) {
	if ca == nil {
		return caKey{}, "", errors.New("x509.signers entry is empty")
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	id, account, caARN := str(ca.CertificateAuthorityID), str(ca.AccountID), str(ca.CertificateAuthorityARN)
	if caARN == "" {
		if id == "" {
			return caKey{}, "", errors.New("x509.signers entry needs certificateAuthorityID, certificateAuthorityARN or certificateAuthorityRef")
		}
		if account == "" {
			account = defaultAccount
		}
		return caKey{account: account, id: id}, "", nil
	}
	parsed, err := arn.Parse(caARN)
	const prefix = "certificate-authority/"
	if err != nil || parsed.Service != "acm-pca" || !strings.HasPrefix(parsed.Resource, prefix) ||
		len(parsed.Resource) == len(prefix) {
		return caKey{}, "", fmt.Errorf("certificateAuthorityARN %q is not an AWS Private CA certificate authority ARN", caARN)
	}
	fromARN := caKey{account: parsed.AccountID, id: strings.TrimPrefix(parsed.Resource, prefix)}
	if (id != "" && id != fromARN.id) || (account != "" && account != fromARN.account) {
		return caKey{}, "", fmt.Errorf(
			"certificateAuthorityARN %q conflicts with certificateAuthorityID/accountID; set only one", caARN)
	}
	return fromARN, parsed.Region, nil
}

// specRegions returns the region each spec CA named by ARN lives in. IAM
// takes only the account and CA ID, so the region is used only to describe
// the CA: a replica ARN shares its primary's ID and is described where it
// lives, which lets the controller's Private CA access be limited to that
// region. CAs named by ID have no entry.
func specRegions(r *resource, defaultAccount string) map[caKey]string {
	regions := map[caKey]string{}
	for _, ca := range specX509Signers(r) {
		k, region, err := resolveCA(ca, defaultAccount)
		if err != nil || k.account == "" || region == "" {
			continue
		}
		regions[k] = region
	}
	return regions
}

// validateX509Signers rejects entries that cannot name a certificate
// authority, name the same one twice, or set a delay the IAM request cannot
// carry. Lower bounds on the delay are left to IAM.
func validateX509Signers(r *resource, defaultAccount string) error {
	seen := map[caKey]int{}
	for i, ca := range specX509Signers(r) {
		k, _, err := resolveCA(ca, defaultAccount)
		if err != nil {
			return ackerr.NewTerminalError(err)
		}
		if d := ca.SigningDelayInHours; d != nil && *d > math.MaxInt32 {
			return ackerr.NewTerminalError(fmt.Errorf(
				"signingDelayInHours %d for certificate authority %s is larger than %d", *d, k, math.MaxInt32))
		}
		if k.account == "" {
			continue
		}
		if j, dup := seen[k]; dup {
			return ackerr.NewTerminalError(fmt.Errorf(
				"x509.signers entries %d and %d both name certificate authority %s", j, i, k))
		}
		seen[k] = i
	}
	return nil
}

// enableDelay is the delay for Enable, which resumes every slot with one
// call: the largest delay the spec sets, so every verifier has at least the
// time its own certificate authority asks for. Nil lets IAM use its default.
func enableDelay(delays map[caKey]*int64) *int64 {
	var max *int64
	for _, d := range delays {
		if d != nil && (max == nil || *d > *max) {
			max = d
		}
	}
	return max
}

func observedEntries(r *resource) []signerEntry {
	if r.ko.Status.OutboundSigners == nil {
		return nil
	}
	entries := make([]signerEntry, 0, len(r.ko.Status.OutboundSigners.X509))
	for _, d := range r.ko.Status.OutboundSigners.X509 {
		if d == nil || d.Configuration == nil || d.Configuration.AccountID == nil ||
			d.Configuration.CertificateAuthorityID == nil || d.Status == nil {
			continue
		}
		entries = append(entries, signerEntry{
			ca:           caKey{account: *d.Configuration.AccountID, id: *d.Configuration.CertificateAuthorityID},
			status:       *d.Status,
			endIsPending: d.EndSigningTime != nil,
		})
	}
	return entries
}

// customPreCompare flags Spec.OutboundSignerConfig when observed signers do not match
// the spec, or when an entry is invalid so that syncX509Signers reports it.
// It makes no AWS calls; the slot work happens in syncX509Signers.
func customPreCompare(delta *ackcompare.Delta, a, b *resource) {
	if !x509Managed(a) {
		return
	}
	account := ownerAccount(b)
	spec, _ := specCAs(a, account)
	needsSync := planX509Toggle(x509Enabled(a), observedEntries(b)).mutates()
	if x509SignersManaged(a) {
		needsSync = x509NeedsSync(spec, x509Enabled(a), observedEntries(b))
	}
	if validateX509Signers(a, account) != nil || needsSync {
		delta.Add("Spec.OutboundSignerConfig", a.ko.Spec.OutboundSignerConfig, b.ko.Spec.OutboundSignerConfig)
	}
}

func x509NeedsSync(spec []caKey, enabled bool, entries []signerEntry) bool {
	inSpec := map[caKey]bool{}
	for _, k := range spec {
		inSpec[k] = true
	}
	if !enabled {
		for _, e := range entries {
			if e.inUse() || !inSpec[e.ca] {
				return true
			}
		}
		return false
	}
	inUse := map[caKey]bool{}
	for _, e := range entries {
		if e.inUse() {
			inUse[e.ca] = true
		}
		// A signer outside the spec that is not on its way out: a slot the
		// spec does not have, or a rotation away from the spec's CA.
		if e.inUse() && !inSpec[e.ca] && !e.endIsPending {
			return true
		}
		if !inSpec[e.ca] && e.status == signerStatusInactive {
			return true
		}
	}
	for _, k := range spec {
		if !inUse[k] {
			return true
		}
	}
	return false
}

// x509Plan is the set of signer calls one reconcile makes, in this order:
// disable, deletes, enable, creates, updates.
type x509Plan struct {
	disable bool
	deletes []caKey
	enable  bool
	creates []caKey
	updates []caKey
	// blocked names signers the controller will not remove while X.509
	// signing is enabled, because retiring a slot stops every slot.
	blocked []string
}

func (p x509Plan) mutates() bool {
	return p.disable || p.enable || len(p.deletes)+len(p.creates)+len(p.updates) > 0
}

// x509SignersManaged reports whether the spec sets x509.signers. An empty
// list is managed and removes every signer; an unset list leaves the
// attached signers alone, so x509.enabled only turns signing off or on.
func x509SignersManaged(r *resource) bool {
	c := specX509(r)
	return c != nil && c.Signers != nil
}

// planX509Toggle plans the calls for a spec that sets x509.enabled but not
// x509.signers: Disable or Enable only, never a create, update or delete.
func planX509Toggle(enabled bool, entries []signerEntry) x509Plan {
	anyInUse, resumable := false, false
	for _, e := range entries {
		anyInUse = anyInUse || e.inUse()
		resumable = resumable || e.status == signerStatusValidating
	}
	return x509Plan{
		disable: !enabled && anyInUse,
		enable:  enabled && !anyInUse && resumable,
	}
}

// planX509Signers decides the signer calls that move the observed entries
// toward the spec. algo holds the key algorithm of every CA it could be
// determined for; a missing entry means unknown.
func planX509Signers(
	spec []caKey,
	enabled bool,
	entries []signerEntry,
	algo map[caKey]string,
) (x509Plan, error) {
	plan := x509Plan{}
	inSpec := map[caKey]bool{}
	for _, k := range spec {
		inSpec[k] = true
	}
	deleted := map[caKey]bool{}
	del := func(k caKey) {
		if !deleted[k] {
			deleted[k] = true
			plan.deletes = append(plan.deletes, k)
		}
	}

	if !enabled {
		for _, e := range entries {
			if e.inUse() {
				plan.disable = true
			}
			// Entries outside the spec are deleted once signing stops. Disable
			// runs first in the same pass, so in-use entries are VALIDATING by
			// the time they are deleted. Deleting a VALIDATING entry stops
			// credentials it issued from verifying; the user accepted that by
			// disabling, and re-enabling would delete the entry anyway.
			if !inSpec[e.ca] {
				del(e.ca)
			}
		}
		return plan, nil
	}

	// One CA per slot: IAM would refuse the second Create.
	specSlots := map[string]caKey{}
	for _, k := range spec {
		a, ok := algo[k]
		if !ok {
			return plan, fmt.Errorf("key algorithm of certificate authority %s is unknown", k)
		}
		if other, dup := specSlots[a]; dup {
			return plan, ackerr.NewTerminalError(fmt.Errorf(
				"certificate authorities %s and %s both use key algorithm %s; a provider holds one X.509 signer per key algorithm",
				other, k, a))
		}
		specSlots[a] = k
	}

	anyInUse := false
	for _, e := range entries {
		if e.inUse() {
			anyInUse = true
			break
		}
	}

	// Signing is stopped everywhere (disabled outside the controller, or
	// x509.enabled just turned back on). Enable resumes every entry that can
	// resume, so first delete every entry outside the spec, as the disabled
	// path does. That includes an entry in a slot the spec still has, such
	// as the outgoing CA of an interrupted rotation: keeping it would let
	// Enable resume it as a signer, so it is deleted even though that cuts
	// short the credentials it issued. An INACTIVE entry has nothing to
	// resume: it stays for the slot handling below, which deletes and
	// recreates it.
	if !anyInUse && len(entries) > 0 {
		resumable := false
		var inactive []signerEntry
		for _, e := range entries {
			switch {
			case !inSpec[e.ca]:
				del(e.ca)
			case e.status == signerStatusInactive:
				inactive = append(inactive, e)
			default:
				resumable = true
			}
		}
		if resumable {
			plan.enable = true
			return plan, nil
		}
		// Nothing to resume: fill the slots below, replacing INACTIVE
		// entries in slots the spec wants.
		entries = inactive
	}

	slots := map[string][]signerEntry{}
	unknownInUse := false
	for _, e := range entries {
		a, known := algo[e.ca]
		if known {
			slots[a] = append(slots[a], e)
		}
		if inSpec[e.ca] {
			continue
		}
		if e.status == signerStatusInactive {
			del(e.ca)
			continue
		}
		if !e.inUse() || e.endIsPending {
			continue
		}
		if !known {
			// Its slot is unknown, so a Create could land in the slot it
			// occupies and fail. No creates or updates until it is read.
			unknownInUse = true
			plan.blocked = append(plan.blocked, fmt.Sprintf(
				"X.509 signer %s is not in spec and its key algorithm could not be read from AWS Private CA, so no signers are added or rotated", e.ca))
			continue
		}
		if _, wanted := specSlots[a]; !wanted {
			plan.blocked = append(plan.blocked, fmt.Sprintf(
				"X.509 signer %s (%s) is not in spec", e.ca, a))
		}
	}

	if unknownInUse {
		return plan, nil
	}

	algos := make([]string, 0, len(specSlots))
	for a := range specSlots {
		algos = append(algos, a)
	}
	sort.Strings(algos)
	for _, a := range algos {
		k := specSlots[a]
		slot := slots[a]
		// The slot's target is the signer that will be signing once any
		// pending handover completes: the in-use entry with no end time.
		var target *signerEntry
		for i := range slot {
			if slot[i].inUse() && !slot[i].endIsPending {
				target = &slot[i]
				break
			}
		}
		if target == nil {
			for i := range slot {
				if slot[i].inUse() {
					target = &slot[i]
					break
				}
			}
		}
		switch {
		case target != nil && target.ca == k:
			// In place, or attached and waiting to start signing.
		case target != nil:
			// Rotate to the spec's CA. When k is the outgoing signer this
			// cancels a rotation that started outside the controller.
			plan.updates = append(plan.updates, k)
		case len(slot) == 0:
			plan.creates = append(plan.creates, k)
		case hasStatus(slot, signerStatusValidating):
			// Update hands over from a stopped, still-published entry.
			plan.updates = append(plan.updates, k)
		default:
			// Every entry is INACTIVE: Update has nothing to hand over from
			// and Create sees the slot as occupied.
			for _, e := range slot {
				del(e.ca)
			}
			plan.creates = append(plan.creates, k)
		}
	}
	return plan, nil
}

func hasStatus(entries []signerEntry, status string) bool {
	for _, e := range entries {
		if e.status == status {
			return true
		}
	}
	return false
}

// listX509Signers returns every X.509 entry, retired ones included.
// GetWorkloadIdentityProvider omits retired entries and caps each format at
// ten, so it cannot be used to decide slot occupancy.
func (rm *resourceManager) listX509Signers(
	ctx context.Context,
	arn *string,
) ([]*svcapitypes.WorkloadIdentityX509OutboundSignerDetail, error) {
	var out []*svcapitypes.WorkloadIdentityX509OutboundSignerDetail
	var marker *string
	for {
		resp, err := rm.sdkapi.ListWorkloadIdentityProviderOutboundSigners(ctx, &svcsdk.ListWorkloadIdentityProviderOutboundSignersInput{
			WorkloadIdentityProviderArn: arn,
			Marker:                      marker,
		})
		rm.metrics.RecordAPICall("READ_MANY", "ListWorkloadIdentityProviderOutboundSigners", err)
		if err != nil {
			return nil, err
		}
		for _, s := range resp.OutboundSigners {
			x, ok := s.Configuration.(*svcsdktypes.WorkloadIdentityOutboundSignerDetailConfigurationMemberX509)
			if s.SignerType != svcsdktypes.WorkloadIdentityOutboundSignerTypeTypeX509 || !ok {
				continue
			}
			d := &svcapitypes.WorkloadIdentityX509OutboundSignerDetail{
				Configuration: &svcapitypes.WorkloadIdentityPrivateCa{
					AccountID:              x.Value.AccountId,
					CertificateAuthorityID: x.Value.CertificateAuthorityId,
				},
				Status:                  aws.String(string(s.Status)),
				StartSigningTime:        metaTime(s.StartSigningTime),
				EndSigningTime:          metaTime(s.EndSigningTime),
				DiscoveryExpirationTime: metaTime(s.DiscoveryExpirationTime),
			}
			out = append(out, d)
		}
		if !resp.IsTruncated || resp.Marker == nil {
			return out, nil
		}
		marker = resp.Marker
	}
}

func metaTime(t *time.Time) *metav1.Time {
	if t == nil {
		return nil
	}
	return &metav1.Time{Time: *t}
}

// iamSigningRegion returns the region IAM's endpoint signs requests in,
// which is the region IAM reads X.509 signer CAs from: us-east-1 for the
// commercial global endpoint, cn-north-1 for aws-cn, us-gov-west-1 for
// GovCloud. It resolves the endpoint with the IAM client's own resolver and
// options, so FIPS and custom resolvers carry over. A custom BaseEndpoint
// resolves with no signing region; the client region is used then.
func iamSigningRegion(ctx context.Context, opts svcsdk.Options) string {
	if opts.EndpointResolverV2 != nil {
		ep, err := opts.EndpointResolverV2.ResolveEndpoint(ctx, svcsdk.EndpointParameters{
			Region:   aws.String(opts.Region),
			Endpoint: opts.BaseEndpoint,
			UseFIPS:  aws.Bool(opts.EndpointOptions.UseFIPSEndpoint == aws.FIPSEndpointStateEnabled),
		})
		if err == nil {
			if schemes, ok := smithyauth.GetAuthOptions(&ep.Properties); ok {
				for _, s := range schemes {
					if r, ok := smithyhttp.GetSigV4SigningRegion(&s.SignerProperties); ok && r != "" {
						return r
					}
				}
			}
		}
	}
	return opts.Region
}

// describeKeyAlgorithm reads a CA's key algorithm from AWS Private CA with
// the same credentials the IAM calls use. An empty region means the region
// IAM reads X.509 signer CAs from.
//
// Only this Describe is called by the controller, but the recommended
// policy needs all four acm-pca actions: IAM calls
// GetCertificateAuthorityCertificate and
// Create/DeleteCertificateAuthorityAssociation with the caller's
// credentials when it attaches or removes a signer.
func (rm *resourceManager) describeKeyAlgorithm(ctx context.Context, k caKey, region string) (string, error) {
	if region == "" {
		region = iamSigningRegion(ctx, rm.sdkapi.Options())
	}
	client := acmpca.NewFromConfig(rm.clientcfg, func(o *acmpca.Options) {
		o.Region = region
	})
	arn := fmt.Sprintf("arn:%s:acm-pca:%s:%s:certificate-authority/%s",
		rm.awsPartition, region, k.account, k.id)
	resp, err := client.DescribeCertificateAuthority(ctx, &acmpca.DescribeCertificateAuthorityInput{
		CertificateAuthorityArn: aws.String(arn),
	})
	rm.metrics.RecordAPICall("READ_ONE", "DescribeCertificateAuthority", err)
	if err != nil {
		// Retryable: the CA may be created after the provider, for example
		// in the same apply.
		var notFound *acmpcatypes.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return "", fmt.Errorf("certificate authority %s not found", arn)
		}
		// The SDK's AccessDeniedException carries no message for this
		// call, so name the CA. For a CA in another account, its owner
		// grants access with acm-pca CreatePermission.
		return "", fmt.Errorf("reading key algorithm of certificate authority %s: %w", arn, err)
	}
	if resp.CertificateAuthority == nil || resp.CertificateAuthority.CertificateAuthorityConfiguration == nil {
		return "", fmt.Errorf("DescribeCertificateAuthority returned no configuration for %s", arn)
	}
	return string(resp.CertificateAuthority.CertificateAuthorityConfiguration.KeyAlgorithm), nil
}

// keyAlgorithms returns the key algorithm of every CA in spec and entries,
// read from AWS Private CA. A CA in the spec that
// cannot be described is an error. An attached CA that cannot be described
// is left unknown; planX509Signers treats it conservatively.
func (rm *resourceManager) keyAlgorithms(
	ctx context.Context,
	spec []caKey,
	regions map[caKey]string,
	entries []signerEntry,
) (map[caKey]string, error) {
	rlog := ackrtlog.FromContext(ctx)
	algo := map[caKey]string{}
	inSpec := map[caKey]bool{}
	for _, k := range spec {
		inSpec[k] = true
	}
	need := append([]caKey{}, spec...)
	for _, e := range entries {
		need = append(need, e.ca)
	}
	for _, k := range need {
		if _, done := algo[k]; done {
			continue
		}
		a, err := rm.describeKeyAlgorithm(ctx, k, regions[k])
		if err != nil {
			if inSpec[k] {
				return nil, err
			}
			rlog.Info("could not read key algorithm of attached certificate authority", "ca", k.String(), "error", err.Error())
			continue
		}
		algo[k] = a
	}
	return algo, nil
}

// retryableSignerError turns an IAM InvalidInput or EntityAlreadyExists
// error from a signer call into a plain error, which the runtime retries.
// Both are terminal for the provider's other calls, but signer calls also
// return them for conditions that clear on their own. InvalidInput: a CA that
// is not ACTIVE yet, or a signer deleted right after Disable.
// EntityAlreadyExists: an SDK retry of a Create whose first attempt
// succeeded; the next pass reads the signer and makes no call. The message
// keeps the full error text, including the operation that failed.
// errors.New drops the error chain on purpose, so the runtime's
// terminal-code check no longer matches it.
func retryableSignerError(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidInput", "EntityAlreadyExists":
			return errors.New(err.Error())
		}
	}
	return err
}

// syncX509Signers runs one planning pass and returns a message when the
// resource is not yet in sync.
func (rm *resourceManager) syncX509Signers(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (notSynced *string, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.syncX509Signers")
	defer func() { exit(err) }()
	defer func() { err = retryableSignerError(err) }()

	account := string(rm.awsAccountID)
	if err = validateX509Signers(desired, account); err != nil {
		return nil, err
	}
	spec, delays := specCAs(desired, account)
	enabled := x509Enabled(desired)
	entries := observedEntries(latest)

	var plan x509Plan
	if !x509SignersManaged(desired) {
		plan = planX509Toggle(enabled, entries)
	} else {
		algo := map[caKey]string{}
		if enabled {
			if algo, err = rm.keyAlgorithms(ctx, spec, specRegions(desired, account), entries); err != nil {
				return nil, err
			}
		}
		if plan, err = planX509Signers(spec, enabled, entries, algo); err != nil {
			return nil, err
		}
	}

	arn := (*string)(desired.ko.Status.ACKResourceMetadata.ARN)
	if plan.disable {
		_, err = rm.sdkapi.DisableWorkloadIdentityProviderOutboundSigner(ctx, &svcsdk.DisableWorkloadIdentityProviderOutboundSignerInput{
			WorkloadIdentityProviderArn: arn,
			SignerType:                  svcsdktypes.WorkloadIdentityOutboundSignerTypeTypeX509,
		})
		rm.metrics.RecordAPICall("UPDATE", "DisableWorkloadIdentityProviderOutboundSigner", err)
		if err != nil {
			return nil, err
		}
	}
	for _, k := range plan.deletes {
		if err = rm.deleteX509Signer(ctx, arn, k); err != nil {
			return nil, err
		}
	}
	if plan.enable {
		_, err = rm.sdkapi.EnableWorkloadIdentityProviderOutboundSigner(ctx, &svcsdk.EnableWorkloadIdentityProviderOutboundSignerInput{
			WorkloadIdentityProviderArn: arn,
			SignerType:                  svcsdktypes.WorkloadIdentityOutboundSignerTypeTypeX509,
			SigningDelayInHours:         int32Ptr(enableDelay(delays)),
		})
		rm.metrics.RecordAPICall("UPDATE", "EnableWorkloadIdentityProviderOutboundSigner", err)
		if err != nil {
			return nil, err
		}
	}
	for _, k := range plan.creates {
		_, err = rm.sdkapi.CreateWorkloadIdentityProviderOutboundSigner(ctx, &svcsdk.CreateWorkloadIdentityProviderOutboundSignerInput{
			WorkloadIdentityProviderArn: arn,
			OutboundSigner:              x509Config(k),
			SigningDelayInHours:         int32Ptr(delays[k]),
		})
		rm.metrics.RecordAPICall("CREATE", "CreateWorkloadIdentityProviderOutboundSigner", err)
		if err != nil {
			return nil, err
		}
	}
	for _, k := range plan.updates {
		_, err = rm.sdkapi.UpdateWorkloadIdentityProviderOutboundSigner(ctx, &svcsdk.UpdateWorkloadIdentityProviderOutboundSignerInput{
			WorkloadIdentityProviderArn: arn,
			OutboundSigner:              x509Config(k),
			SigningDelayInHours:         int32Ptr(delays[k]),
		})
		rm.metrics.RecordAPICall("UPDATE", "UpdateWorkloadIdentityProviderOutboundSigner", err)
		if err != nil {
			return nil, err
		}
	}

	switch {
	case len(plan.blocked) > 0:
		msg := strings.Join(plan.blocked, "; ") +
			". Removing it stops every X.509 slot, so set outboundSignerConfig.x509.enabled to false to remove it."
		notSynced = &msg
	case plan.mutates():
		notSynced = aws.String(secondarySyncPendingMessage)
	}
	return notSynced, nil
}

func (rm *resourceManager) deleteX509Signer(ctx context.Context, arn *string, k caKey) error {
	_, err := rm.sdkapi.DeleteWorkloadIdentityProviderOutboundSigner(ctx, &svcsdk.DeleteWorkloadIdentityProviderOutboundSignerInput{
		WorkloadIdentityProviderArn: arn,
		OutboundSigner:              x509Config(k),
	})
	rm.metrics.RecordAPICall("DELETE", "DeleteWorkloadIdentityProviderOutboundSigner", err)
	if isNoSuchEntity(err) {
		return nil
	}
	return err
}

// removeAllX509Signers clears every X.509 entry so the provider can be
// deleted: IAM refuses DeleteWorkloadIdentityProvider while any entry,
// retired ones included, remains. Its InvalidInput errors are retried like
// those from syncX509Signers, so deletion is not left terminal.
func (rm *resourceManager) removeAllX509Signers(ctx context.Context, r *resource) (err error) {
	defer func() { err = retryableSignerError(err) }()
	arn := (*string)(r.ko.Status.ACKResourceMetadata.ARN)
	signers, err := rm.listX509Signers(ctx, arn)
	if err != nil {
		if isNoSuchEntity(err) {
			return nil
		}
		return err
	}
	ko := r.ko.DeepCopy()
	if ko.Status.OutboundSigners == nil {
		ko.Status.OutboundSigners = &svcapitypes.WorkloadIdentityOutboundSigners{}
	}
	ko.Status.OutboundSigners.X509 = signers
	entries := observedEntries(&resource{ko})
	for _, e := range entries {
		if e.inUse() {
			_, err = rm.sdkapi.DisableWorkloadIdentityProviderOutboundSigner(ctx, &svcsdk.DisableWorkloadIdentityProviderOutboundSignerInput{
				WorkloadIdentityProviderArn: arn,
				SignerType:                  svcsdktypes.WorkloadIdentityOutboundSignerTypeTypeX509,
			})
			rm.metrics.RecordAPICall("UPDATE", "DisableWorkloadIdentityProviderOutboundSigner", err)
			if err != nil {
				return err
			}
			break
		}
	}
	for _, e := range entries {
		if err = rm.deleteX509Signer(ctx, arn, e.ca); err != nil {
			return err
		}
	}
	return nil
}

func x509Config(k caKey) svcsdktypes.WorkloadIdentityOutboundSignerConfiguration {
	return &svcsdktypes.WorkloadIdentityOutboundSignerConfigurationMemberX509{
		Value: svcsdktypes.WorkloadIdentityPrivateCa{
			AccountId:              aws.String(k.account),
			CertificateAuthorityId: aws.String(k.id),
		},
	}
}

func int32Ptr(v *int64) *int32 {
	if v == nil {
		return nil
	}
	return aws.Int32(int32(*v))
}
