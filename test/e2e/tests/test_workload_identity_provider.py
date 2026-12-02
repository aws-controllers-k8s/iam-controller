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

"""Integration tests for the IAM WorkloadIdentityProvider resource"""

import json
import time

import pytest
from kubernetes.client.rest import ApiException

from acktest.k8s import condition
from acktest.k8s import resource as k8s
from acktest.resources import random_suffix_name
from e2e import service_marker, CRD_GROUP, CRD_VERSION, load_resource
from e2e.replacement_values import REPLACEMENT_VALUES
from e2e import tag
from e2e import workload_identity_provider as wip

RESOURCE_PLURAL = "workloadidentityproviders"

MODIFY_WAIT_AFTER_SECONDS = 10

# wait_on_condition_after defaults to checking once a minute, which makes every
# wait last at least 60s. Poll often enough to return as soon as the reconcile
# finishes, within the same 120s overall.
SYNCED_POLL = {"period_length": 5, "wait_periods": 24}


def resource_policy(account_id, actions):
    # A provider resource policy must not name a Resource: it applies to the
    # provider it is attached to, and IAM rejects one that does.
    return json.dumps({
        "Version": "2012-10-17",
        "Statement": [{
            "Effect": "Allow",
            "Principal": {"AWS": f"arn:aws:iam::{account_id}:root"},
            "Action": actions,
        }],
    })


def create_provider(resource_file, replacements):
    name = replacements["PROVIDER_NAME"]
    resource_data = load_resource(resource_file, additional_replacements=replacements)
    ref = k8s.CustomResourceReference(
        CRD_GROUP, CRD_VERSION, RESOURCE_PLURAL, name, namespace="default",
    )
    k8s.create_custom_resource(ref, resource_data)
    cr = k8s.wait_resource_consumed_by_controller(ref)
    assert cr is not None
    assert k8s.wait_on_condition_after(
        ref, condition.CONDITION_TYPE_RESOURCE_SYNCED, "True", **SYNCED_POLL,
    )
    return ref, k8s.get_resource(ref)


def patch_and_wait_synced(ref, updates):
    """Patches the CR and waits for ResourceSynced=True from a reconcile that
    ran after the patch, not a stale condition from an earlier one."""
    synced_before = condition.get_synced_last_transition_time(ref)
    k8s.patch_custom_resource(ref, updates)
    assert k8s.wait_on_condition_after(
        ref, condition.CONDITION_TYPE_RESOURCE_SYNCED, "True",
        last_transition_after=synced_before, **SYNCED_POLL,
    )


def delete_provider(ref, provider_arn):
    _, deleted = k8s.delete_custom_resource(ref, 3, 10)
    assert deleted
    wip.wait_until_deleted(provider_arn)


@pytest.fixture
def account_provider():
    name = random_suffix_name("ack-wip-test", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "PROVIDER_NAME": name,
        "DOMAIN": f"{name}.eks.aws.dev",
        "DESCRIPTION": "ACK e2e test provider",
        "TAG_KEY": "tag1",
        "TAG_VALUE": "val1",
    })
    ref, cr = create_provider("workload_identity_provider_simple", replacements)

    yield ref, cr

    try:
        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
    except:
        pass


@pytest.fixture
def organization_provider():
    if not wip.organization_iam_resources_enabled():
        pytest.skip("requires an organization management account with OrganizationIamResources enabled")
    name = random_suffix_name("ack-wip-org-test", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "PROVIDER_NAME": name,
        "DOMAIN": f"{name}.eks.aws.dev",
    })
    ref, cr = create_provider("workload_identity_provider_organization", replacements)

    yield ref, cr

    try:
        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
    except:
        pass


@pytest.fixture
def adopted_provider():
    name = random_suffix_name("ack-wip-adopt-test", 32)
    provider_arn = wip.create(
        name, f"{name}.eks.aws.dev", tags=[{"Key": "tag1", "Value": "val1"}],
    )

    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "PROVIDER_NAME": name,
        "ADOPTION_POLICY": "adopt",
        "ADOPTION_FIELDS": f"{{\\\"arn\\\": \\\"{provider_arn}\\\"}}",
    })
    # Built up front so cleanup still has the reference when create_provider
    # fails after creating the CR.
    ref = k8s.CustomResourceReference(
        CRD_GROUP, CRD_VERSION, RESOURCE_PLURAL, name, namespace="default",
    )
    try:
        ref, cr = create_provider("workload_identity_provider_adoption", replacements)
        yield ref, cr, provider_arn
    finally:
        try:
            k8s.delete_custom_resource(ref, 3, 10)
        except:
            pass
        wip.delete(provider_arn)


@service_marker
class TestWorkloadIdentityProvider:

    def test_crud(self, account_provider):
        (ref, cr) = account_provider
        provider_arn = cr["status"]["ackResourceMetadata"]["arn"]
        name = cr["spec"]["name"]

        # IAM defaults an omitted scope to ACCOUNT, and the controller
        # late-initializes it into the spec.
        assert cr["spec"]["resourceScope"] == "ACCOUNT"
        assert cr["status"]["providerID"]
        signers = cr["status"]["outboundSigners"]
        assert signers["oidcIssuerURI"]
        assert len(signers["jwt"]) > 0

        latest = wip.get(provider_arn)
        assert latest is not None
        assert latest["ProviderName"] == name
        assert latest["Scheme"] == "SPIFFE"
        assert latest["WorkloadIdentityDomain"] == f"{name}.eks.aws.dev"
        assert latest["ResourceScope"] == "ACCOUNT"
        assert tag.cleaned(latest["Tags"]) == [{"Key": "tag1", "Value": "val1"}]

        # Add a tag, change a value and remove a tag in one update.
        updates = {
            "spec": {
                "tags": [
                    {"key": "tag1", "value": "newval"},
                    {"key": "tag2", "value": "val2"},
                ],
            },
        }
        patch_and_wait_synced(ref, updates)

        latest = wip.get(provider_arn)
        assert sorted(tag.cleaned(latest["Tags"]), key=lambda t: t["Key"]) == [
            {"Key": "tag1", "Value": "newval"},
            {"Key": "tag2", "Value": "val2"},
        ]

        updates = {"spec": {"tags": [{"key": "tag2", "value": "val2"}]}}
        patch_and_wait_synced(ref, updates)

        latest = wip.get(provider_arn)
        assert tag.cleaned(latest["Tags"]) == [{"Key": "tag2", "Value": "val2"}]

        # Removing the defaulted scope is repaired by late initialization.
        patch_and_wait_synced(ref, {"spec": {"resourceScope": None}})
        assert k8s.get_resource(ref)["spec"]["resourceScope"] == "ACCOUNT"

        # Admission rejects changed immutable values, while removing an
        # immutable field reaches the controller and must become terminal.
        with pytest.raises(ApiException) as exc:
            k8s.patch_custom_resource(ref, {"spec": {"domain": "changed.eks.aws.dev"}})
        assert exc.value.status == 422

        k8s.patch_custom_resource(ref, {"spec": {"description": None}})
        time.sleep(MODIFY_WAIT_AFTER_SECONDS)
        assert k8s.wait_on_condition(ref, condition.CONDITION_TYPE_TERMINAL, "True")
        assert "immutable fields cannot be changed" in k8s.get_resource_condition(
            ref, condition.CONDITION_TYPE_TERMINAL,
        )["message"]

        delete_provider(ref, provider_arn)

    def test_resource_policy_requires_organization_scope(self, account_provider):
        (ref, cr) = account_provider
        provider_arn = cr["status"]["ackResourceMetadata"]["arn"]
        account_id = cr["status"]["ackResourceMetadata"]["ownerAccountID"]

        updates = {
            "spec": {
                "policyDocument": resource_policy(account_id, "iam:AssociateWorkloadIdentityTemplate"),
            },
        }
        k8s.patch_custom_resource(ref, updates)
        time.sleep(MODIFY_WAIT_AFTER_SECONDS)
        assert k8s.wait_on_condition(
            ref, condition.CONDITION_TYPE_TERMINAL, "True", **SYNCED_POLL,
        )
        terminal = k8s.get_resource_condition(ref, condition.CONDITION_TYPE_TERMINAL)
        assert "organization-scoped" in terminal["message"]

        # Removing the policy clears the terminal condition.
        patch_and_wait_synced(ref, {"spec": {"policyDocument": None}})

        delete_provider(ref, provider_arn)

    def test_organization_resource_policy(self, organization_provider):
        (ref, cr) = organization_provider
        provider_arn = cr["status"]["ackResourceMetadata"]["arn"]
        # The ARN is owned by the organization ID; principals name the
        # management account that owns the provider.
        account_id = cr["status"]["ackResourceMetadata"]["ownerAccountID"]

        assert provider_arn.split(":")[4].startswith("o-")
        assert cr["spec"]["resourceScope"] == "ORGANIZATION"
        assert wip.get_resource_policy(provider_arn) is None

        policy = resource_policy(account_id, "iam:AssociateWorkloadIdentityTemplate")
        patch_and_wait_synced(ref, {"spec": {"policyDocument": policy}})
        assert wip.get_resource_policy(provider_arn) == json.loads(policy)

        policy = resource_policy(account_id, [
            "iam:AssociateWorkloadIdentityTemplate",
            "iam:DisassociateWorkloadIdentityTemplate",
        ])
        patch_and_wait_synced(ref, {"spec": {"policyDocument": policy}})
        assert wip.get_resource_policy(provider_arn) == json.loads(policy)

        patch_and_wait_synced(ref, {"spec": {"policyDocument": None}})
        assert wip.get_resource_policy(provider_arn) is None

        delete_provider(ref, provider_arn)

    def test_adopt(self, adopted_provider):
        (ref, cr, provider_arn) = adopted_provider
        name = ref.name

        # The adopted spec is populated from IAM.
        assert cr["status"]["ackResourceMetadata"]["arn"] == provider_arn
        assert cr["spec"]["name"] == name
        assert cr["spec"]["scheme"] == "SPIFFE"
        assert cr["spec"]["domain"] == f"{name}.eks.aws.dev"
        assert cr["spec"]["resourceScope"] == "ACCOUNT"
        assert cr["status"]["outboundSigners"]["oidcIssuerURI"]

        patch_and_wait_synced(ref, {"spec": {"tags": [{"key": "tag1", "value": "newval"}]}})
        latest = wip.get(provider_arn)
        assert tag.cleaned(latest["Tags"]) == [{"Key": "tag1", "Value": "newval"}]

        # deletion-policy: retain leaves the provider in IAM.
        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
        assert wip.get(provider_arn) is not None
