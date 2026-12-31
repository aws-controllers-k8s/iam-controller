# Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License"). You may
# not use this file except in compliance with the License. A copy of the
# License is located at
#
# 	 http://aws.amazon.com/apache2.0/
#
# or in the "license" file accompanying this file. This file is distributed
# on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
# express or implied. See the License for the specific language governing
# permissions and limitations under the License.

"""Integration tests for WorkloadIdentityProvider X.509 outbound signers"""

import collections
import datetime
import logging

import pytest

from acktest.aws.identity import get_account_id
from acktest.k8s import condition
from acktest.k8s import resource as k8s
from acktest.resources import random_suffix_name
from e2e import service_marker, CRD_GROUP, CRD_VERSION, load_resource
from e2e.replacement_values import REPLACEMENT_VALUES
from e2e import private_ca
from e2e import workload_identity_provider as wip

RESOURCE_PLURAL = "workloadidentityproviders"

# wait_on_condition_after defaults to checking once a minute. Poll often
# enough to return as soon as the reconcile finishes.
SYNCED_POLL = {"period_length": 5, "wait_periods": 24}

BLOCKED_REMOVAL_MESSAGE = "set outboundSignerConfig.x509.enabled to false to remove it"


# IAM statuses of a signer that signs or is about to.
IN_USE = ("ACTIVE", "IN_TRANSITION")

SignerCAs = collections.namedtuple("SignerCAs", ["rsa", "ec", "rsa_next"])


@pytest.fixture
def signer_cas():
    """An RSA and an EC CA, which fill two X.509 signer slots, and a second
    RSA CA to rotate the RSA slot to. Each CA takes minutes to create and
    bills until it is deleted, so a single test uses them: pytest-xdist
    creates module-scoped fixtures once per worker, which could create a set
    per worker."""
    cas = SignerCAs(
        rsa=private_ca.ServiceAffiliatedCertificateAuthority("ack-wip-x509-rsa", key_algorithm="RSA_2048"),
        ec=private_ca.ServiceAffiliatedCertificateAuthority("ack-wip-x509-ec", key_algorithm="EC_prime256v1"),
        rsa_next=private_ca.ServiceAffiliatedCertificateAuthority("ack-wip-x509-rsa-next", key_algorithm="RSA_2048"),
    )
    try:
        for ca in cas:
            ca.bootstrap()
        yield cas
    finally:
        for ca in cas:
            try:
                ca.cleanup()
            except Exception:
                logging.exception("failed to clean up certificate authority %s", ca.arn)


def by_id(ca, **extra):
    """An outboundSignerConfig.x509.signers entry naming the CA by ID in the provider's account."""
    return {"certificateAuthorityID": ca.ca_id, **extra}


def by_arn(ca, **extra):
    return {"certificateAuthorityARN": ca.arn, **extra}


def new_provider(x509_signers):
    """Creates a provider CR with the given X.509 signers and returns its
    reference without waiting for it to sync."""
    name = random_suffix_name("ack-wip-x509", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({"PROVIDER_NAME": name, "DOMAIN": f"{name}.eks.aws.dev"})
    resource_data = load_resource("workload_identity_provider_x509", additional_replacements=replacements)
    resource_data["spec"]["outboundSignerConfig"] = {"x509": {"signers": x509_signers}}
    ref = k8s.CustomResourceReference(
        CRD_GROUP, CRD_VERSION, RESOURCE_PLURAL, name, namespace="default",
    )
    k8s.create_custom_resource(ref, resource_data)
    assert k8s.wait_resource_consumed_by_controller(ref) is not None
    return ref


def wait_synced(ref, after=None):
    """Waits for ResourceSynced=True, from a reconcile after `after` when it
    is set."""
    kwargs = dict(SYNCED_POLL)
    if after is not None:
        kwargs["last_transition_after"] = after
    assert k8s.wait_on_condition_after(
        ref, condition.CONDITION_TYPE_RESOURCE_SYNCED, "True", **kwargs,
    )
    return k8s.get_resource(ref)


def patch_and_wait_synced(ref, updates):
    synced_before = condition.get_synced_last_transition_time(ref)
    k8s.patch_custom_resource(ref, updates)
    return wait_synced(ref, after=synced_before)


def provider_arn(cr):
    return cr["status"]["ackResourceMetadata"]["arn"]


def status_signers(cr):
    """Maps CA ID to the status entry for each X.509 signer on the CR."""
    signers = (cr["status"].get("outboundSigners") or {}).get("x509") or []
    return {s["configuration"]["certificateAuthorityID"]: s for s in signers}


def iam_signers(arn):
    """Maps CA ID to the X.509 signer entry IAM returns."""
    resp = wip.client().list_workload_identity_provider_outbound_signers(
        WorkloadIdentityProviderArn=arn,
    )
    return {
        s["Configuration"]["X509"]["CertificateAuthorityId"]: s
        for s in resp["OutboundSigners"] if s["SignerType"] == "X509"
    }


def parse_time(value):
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))


@pytest.fixture
def providers():
    """Tracks provider CRs a test creates and deletes whatever is left."""
    refs = []
    yield refs
    for ref in refs:
        try:
            k8s.delete_custom_resource(ref, 3, 10)
        except Exception:
            pass


@service_marker
class TestWorkloadIdentityProviderX509Signers:

    # TODO: remove this skip once IAM accepts an X.509 signer for a second key
    # algorithm again.
    #
    # Every scenario in this test attaches two signers to one provider, an
    # RSA_2048 CA and an EC_prime256v1 CA. Since late December 2026,
    # CreateWorkloadIdentityProviderOutboundSigner rejects the second signer
    # with 409 EntityAlreadyExists ("already has an outbound signer for X509
    # credentials signed with <algorithm of the second CA>"), whichever
    # algorithm is attached first, and ListWorkloadIdentityProviderOutboundSigners
    # shows only the first signer. The controller plans one signer per key
    # algorithm, as the IAM documentation describes ("A provider can have one
    # X.509 signer for each key algorithm, such as RSA_2048 and EC_prime256v1"),
    # so the provider never reaches ResourceSynced=True and this test times
    # out. The last passing run was on 2026-12-23. IAM agent and workload
    # identity is in preview, and the change is not in the IAM release notes.
    @pytest.mark.skip(
        reason="IAM rejects a second X.509 signer with a different key algorithm "
               "(409 EntityAlreadyExists), contrary to its documentation"
    )
    def test_signer_lifecycle(self, signer_cas, providers):
        """Runs each CA-backed scenario in turn on the same CAs. Each
        scenario uses its own provider."""
        self._create_with_two_slots(signer_cas, providers)
        self._signing_delay_per_ca(signer_cas, providers)
        self._remove_in_use_signer(signer_cas, providers)
        self._delete_releases_associations(signer_cas, providers)
        self._rotate_slot(signer_cas, providers)
        self._unset_and_empty_signers(signer_cas, providers)
        self._recover_from_disable_outside_controller(signer_cas, providers)

    def _create_with_two_slots(self, signer_cas, providers):
        rsa, ec = signer_cas.rsa, signer_cas.ec
        account = str(get_account_id())
        ref = new_provider([by_id(rsa), by_arn(ec)])
        providers.append(ref)
        cr = wait_synced(ref)
        arn = provider_arn(cr)

        signers = status_signers(cr)
        assert set(signers) == {rsa.ca_id, ec.ca_id}
        for s in signers.values():
            # An entry named by ID defaults to the provider's account.
            assert s["configuration"]["accountID"] == account
        assert set(iam_signers(arn)) == {rsa.ca_id, ec.ca_id}
        for ca in (rsa, ec):
            private_ca.wait_until_associated(ca.arn, arn, True)

    def _signing_delay_per_ca(self, signer_cas, providers):
        rsa, ec = signer_cas.rsa, signer_cas.ec
        delays = {rsa.ca_id: 1, ec.ca_id: 2}
        before = datetime.datetime.now(datetime.timezone.utc)
        ref = new_provider([
            by_id(rsa, signingDelayInHours=delays[rsa.ca_id]),
            by_id(ec, signingDelayInHours=delays[ec.ca_id]),
        ])
        providers.append(ref)
        cr = wait_synced(ref)
        after = datetime.datetime.now(datetime.timezone.utc)

        signers = status_signers(cr)
        assert set(signers) == set(delays)
        for ca_id, hours in delays.items():
            start = parse_time(signers[ca_id]["startSigningTime"])
            delay = datetime.timedelta(hours=hours)
            assert before + delay - datetime.timedelta(minutes=1) <= start, ca_id
            assert start <= after + delay + datetime.timedelta(minutes=5), ca_id

    def _remove_in_use_signer(self, signer_cas, providers):
        rsa, ec = signer_cas.rsa, signer_cas.ec
        ref = new_provider([by_id(rsa), by_id(ec)])
        providers.append(ref)
        arn = provider_arn(wait_synced(ref))

        # Removing an in-use slot needs signing stopped, so while enabled the
        # controller leaves it attached and says how to proceed.
        k8s.patch_custom_resource(ref, {"spec": {"outboundSignerConfig": {"x509": {"signers": [by_id(ec)]}}}})
        assert k8s.wait_on_condition(
            ref, condition.CONDITION_TYPE_RESOURCE_SYNCED, "False", **SYNCED_POLL,
        )
        message = k8s.get_resource_condition(ref, condition.CONDITION_TYPE_RESOURCE_SYNCED)["message"]
        assert rsa.ca_id in message
        assert BLOCKED_REMOVAL_MESSAGE in message
        assert set(iam_signers(arn)) == {rsa.ca_id, ec.ca_id}

        # Disabling stops every slot and deletes the entry outside the spec.
        cr = patch_and_wait_synced(ref, {"spec": {"outboundSignerConfig": {"x509": {"enabled": False}}}})
        assert set(status_signers(cr)) == {ec.ca_id}
        assert set(iam_signers(arn)) == {ec.ca_id}
        private_ca.wait_until_associated(rsa.arn, arn, False)

        cr = patch_and_wait_synced(ref, {"spec": {"outboundSignerConfig": {"x509": {"enabled": True}}}})
        assert set(status_signers(cr)) == {ec.ca_id}
        signers = iam_signers(arn)
        assert set(signers) == {ec.ca_id}
        assert signers[ec.ca_id]["Status"] in IN_USE, "Enable resumed the remaining slot"

    def _delete_releases_associations(self, signer_cas, providers):
        rsa, ec = signer_cas.rsa, signer_cas.ec
        ref = new_provider([by_id(rsa), by_id(ec)])
        providers.append(ref)
        arn = provider_arn(wait_synced(ref))
        for ca in (rsa, ec):
            private_ca.wait_until_associated(ca.arn, arn, True)

        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
        wip.wait_until_deleted(arn)
        for ca in (rsa, ec):
            private_ca.wait_until_associated(ca.arn, arn, False)

    def _rotate_slot(self, signer_cas, providers):
        rsa, ec, rsa_next = signer_cas
        ref = new_provider([by_id(rsa), by_id(ec)])
        providers.append(ref)
        arn = provider_arn(wait_synced(ref))

        # A different CA with the same key algorithm takes over the slot
        # through Update while signing stays enabled. Its delay is sent on
        # the rotation.
        before = datetime.datetime.now(datetime.timezone.utc)
        cr = patch_and_wait_synced(ref, {"spec": {"outboundSignerConfig": {"x509": {"signers": [
            by_id(rsa_next, signingDelayInHours=1), by_id(ec),
        ]}}}})
        after = datetime.datetime.now(datetime.timezone.utc)

        signers = status_signers(cr)
        # The outgoing CA stays attached until the handover completes.
        assert set(signers) == {rsa.ca_id, rsa_next.ca_id, ec.ca_id}
        assert set(iam_signers(arn)) == {rsa.ca_id, rsa_next.ca_id, ec.ca_id}
        assert signers[rsa.ca_id].get("endSigningTime"), "the outgoing CA has an end time"
        assert not signers[rsa_next.ca_id].get("endSigningTime")
        assert signers[rsa_next.ca_id]["status"] in ("IN_TRANSITION", "ACTIVE")
        start = parse_time(signers[rsa_next.ca_id]["startSigningTime"])
        hour = datetime.timedelta(hours=1)
        assert before + hour - datetime.timedelta(minutes=1) <= start <= after + hour + datetime.timedelta(minutes=5)
        private_ca.wait_until_associated(rsa_next.arn, arn, True)

    def _unset_and_empty_signers(self, signer_cas, providers):
        rsa, ec = signer_cas.rsa, signer_cas.ec
        ref = new_provider([by_id(rsa), by_id(ec)])
        providers.append(ref)
        arn = provider_arn(wait_synced(ref))

        # With signers unset, enabled only stops or resumes signing and the
        # attached signers stay.
        patch_and_wait_synced(ref, {"spec": {"outboundSignerConfig": {"x509": {
            "signers": None, "enabled": False,
        }}}})
        signers = iam_signers(arn)
        assert set(signers) == {rsa.ca_id, ec.ca_id}
        assert all(s["Status"] not in IN_USE for s in signers.values())

        patch_and_wait_synced(ref, {"spec": {"outboundSignerConfig": {"x509": {"enabled": True}}}})
        signers = iam_signers(arn)
        assert set(signers) == {rsa.ca_id, ec.ca_id}
        assert all(s["Status"] in IN_USE for s in signers.values())

        # An empty list removes every signer once signing is stopped.
        cr = patch_and_wait_synced(ref, {"spec": {"outboundSignerConfig": {"x509": {
            "signers": [], "enabled": False,
        }}}})
        assert cr["spec"]["outboundSignerConfig"]["x509"]["signers"] == []
        assert iam_signers(arn) == {}
        for ca in (rsa, ec):
            private_ca.wait_until_associated(ca.arn, arn, False)

    def _recover_from_disable_outside_controller(self, signer_cas, providers):
        rsa, ec = signer_cas.rsa, signer_cas.ec
        ref = new_provider([by_id(rsa), by_id(ec)])
        providers.append(ref)
        arn = provider_arn(wait_synced(ref))

        wip.client().disable_workload_identity_provider_outbound_signer(
            WorkloadIdentityProviderArn=arn, SignerType="X509",
        )
        assert all(s["Status"] not in IN_USE for s in iam_signers(arn).values())

        # A tag change makes the controller read the provider again without
        # waiting for the resync period. It sees nothing signing and enables
        # signing again.
        patch_and_wait_synced(ref, {"spec": {"tags": [{"key": "recover", "value": "x509"}]}})
        signers = iam_signers(arn)
        assert set(signers) == {rsa.ca_id, ec.ca_id}
        assert all(s["Status"] in IN_USE for s in signers.values())

    def test_invalid_entry_is_terminal(self, providers):
        # Needs no CA: the entry does not name a Private CA at all.
        ref = new_provider([{
            "certificateAuthorityARN": "arn:aws:kms:us-east-1:111122223333:key/not-a-ca",
        }])
        providers.append(ref)
        assert k8s.wait_on_condition(ref, condition.CONDITION_TYPE_TERMINAL, "True", **SYNCED_POLL)
        message = k8s.get_resource_condition(ref, condition.CONDITION_TYPE_TERMINAL)["message"]
        assert "not an AWS Private CA certificate authority ARN" in message
