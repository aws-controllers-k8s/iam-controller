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

"""Integration tests for the IAM WorkloadIdentityTemplate resource"""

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
from e2e import workload_identity_template as wit

PROVIDER_PLURAL = "workloadidentityproviders"
TEMPLATE_PLURAL = "workloadidentitytemplates"

CONDITION_TYPE_RECOVERABLE = "ACK.Recoverable"

# wait_on_condition_after defaults to checking once a minute, which makes every
# wait last at least 60s. Poll often enough to return as soon as the reconcile
# finishes, within the same 120s overall.
SYNCED_POLL = {"period_length": 5, "wait_periods": 24}

PATH_PATTERN = (
    "{aws:WorkloadAttestation/aws/eks/ClusterName}/"
    "{aws:WorkloadAttestation/aws/eks/Namespace}/"
    "{aws:WorkloadAttestation/aws/eks/ServiceAccount}"
)
EKS_DEFINITION_PATH_PATTERN = (
    "{aws:RequestedRegion}/eks/"
    "{aws:WorkloadAttestation/aws/eks/ClusterName}/ns/"
    "{aws:WorkloadAttestation/aws/eks/Namespace}/sa/"
    "{aws:WorkloadAttestation/aws/eks/ServiceAccount}"
)


def attestation_policy(namespace):
    return json.dumps({
        "Version": "2012-10-17",
        "Statement": [{
            "Sid": "AttestEksWorkload",
            "Effect": "Allow",
            "Principal": {"AWS": "*"},
            "Action": "sts:IssueWorkloadIdentityContext",
            "Condition": {"StringEquals": {"aws:WorkloadAttestation/aws/eks/Namespace": namespace}},
        }],
    })


def create(plural, resource_file, name, replacements):
    resource_data = load_resource(resource_file, additional_replacements=replacements)
    ref = k8s.CustomResourceReference(CRD_GROUP, CRD_VERSION, plural, name, namespace="default")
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


def delete_quietly(ref):
    try:
        k8s.delete_custom_resource(ref, 3, 10)
    except:
        pass


@pytest.fixture
def provider():
    name = random_suffix_name("ack-wit-provider", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "PROVIDER_NAME": name,
        "DOMAIN": f"{name}.eks.aws.dev",
        "DESCRIPTION": "ACK e2e test provider",
        "TAG_KEY": "tag1",
        "TAG_VALUE": "val1",
    })
    ref, cr = create(PROVIDER_PLURAL, "workload_identity_provider_simple", name, replacements)

    yield ref, cr

    delete_quietly(ref)


@pytest.fixture
def alternate_provider():
    name = random_suffix_name("ack-wit-provider-alt", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "PROVIDER_NAME": name,
        "DOMAIN": f"{name}.eks.aws.dev",
        "DESCRIPTION": "ACK e2e alternate provider",
        "TAG_KEY": "tag1",
        "TAG_VALUE": "val1",
    })
    ref, cr = create(PROVIDER_PLURAL, "workload_identity_provider_simple", name, replacements)

    yield ref, cr

    delete_quietly(ref)


@pytest.fixture
def organization_provider():
    if not wip.organization_iam_resources_enabled():
        pytest.skip("requires an organization management account with OrganizationIamResources enabled")
    name = random_suffix_name("ack-wit-org-provider", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "PROVIDER_NAME": name,
        "DOMAIN": f"{name}.eks.aws.dev",
    })
    ref, cr = create(
        PROVIDER_PLURAL, "workload_identity_provider_organization", name, replacements,
    )

    yield ref, cr

    delete_quietly(ref)


@pytest.fixture
def template(provider):
    (provider_ref, _) = provider
    name = random_suffix_name("ack-wit-test", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "TEMPLATE_NAME": name,
        "PROVIDER_NAME": provider_ref.name,
        "DESCRIPTION": "ACK e2e test template",
        "PATH_PREFIX": "eks/ack-test",
        "PATH_PATTERN": PATH_PATTERN,
        "ATTESTATION_POLICY": attestation_policy("ack-test"),
        "TAG_KEY": "tag1",
        "TAG_VALUE": "val1",
    })
    ref, cr = create(TEMPLATE_PLURAL, "workload_identity_template_simple", name, replacements)

    yield ref, cr

    delete_quietly(ref)


@pytest.fixture
def definition_template(provider):
    (provider_ref, _) = provider
    name = random_suffix_name("ack-wit-def-test", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "TEMPLATE_NAME": name,
        "PROVIDER_NAME": provider_ref.name,
        "DESCRIPTION": "ACK EKS definition template",
        "PATH_PREFIX": "eks/ack-definition",
        "TAG_KEY": "tag1",
        "TAG_VALUE": "val1",
    })
    ref, cr = create(
        TEMPLATE_PLURAL, "workload_identity_template_definition", name, replacements,
    )

    yield ref, cr

    delete_quietly(ref)


@pytest.fixture
def organization_template(organization_provider):
    (provider_ref, _) = organization_provider
    name = random_suffix_name("ack-wit-org-test", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "TEMPLATE_NAME": name,
        "PROVIDER_NAME": provider_ref.name,
        "DESCRIPTION": "ACK e2e organization template",
        "PATH_PREFIX": "eks/ack-org-test",
        "PATH_PATTERN": PATH_PATTERN,
        "ATTESTATION_POLICY": attestation_policy("ack-org-test"),
        "TAG_KEY": "tag1",
        "TAG_VALUE": "val1",
    })
    ref, cr = create(
        TEMPLATE_PLURAL, "workload_identity_template_organization", name, replacements,
    )

    yield ref, cr

    delete_quietly(ref)


@pytest.fixture
def minimal_template(provider):
    (_, provider_cr) = provider
    name = random_suffix_name("ack-wit-min-test", 32)
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update({
        "TEMPLATE_NAME": name,
        "PROVIDER_ARN": provider_cr["status"]["ackResourceMetadata"]["arn"],
        "PATH_PATTERN": PATH_PATTERN,
    })
    ref, cr = create(TEMPLATE_PLURAL, "workload_identity_template_minimal", name, replacements)

    yield ref, cr

    delete_quietly(ref)


@service_marker
class TestWorkloadIdentityTemplate:

    def test_crud(self, provider, alternate_provider, template):
        (_, provider_cr) = provider
        (alternate_provider_ref, _) = alternate_provider
        (ref, cr) = template
        provider_arn = provider_cr["status"]["ackResourceMetadata"]["arn"]
        template_arn = cr["status"]["ackResourceMetadata"]["arn"]
        name = cr["spec"]["name"]

        assert k8s.get_resource_condition(ref, "ACK.ReferencesResolved")["status"] == "True"
        # IAM defaults an omitted scope to ACCOUNT, and the controller
        # late-initializes it into the spec.
        assert cr["spec"]["resourceScope"] == "ACCOUNT"

        latest = wit.get(template_arn)
        assert latest is not None
        assert latest["Name"] == name
        assert latest["WorkloadIdentityProviderArn"] == provider_arn
        assert latest["Description"] == "ACK e2e test template"
        assert latest["PathPrefix"] == "eks/ack-test"
        assert latest["PathPattern"] == PATH_PATTERN
        assert latest["ResourceScope"] == "ACCOUNT"
        assert tag.cleaned(latest["Tags"]) == [{"Key": "tag1", "Value": "val1"}]
        assert wit.get_attestation_policy(template_arn) == json.loads(attestation_policy("ack-test"))

        # Change a tag value and add a tag, then remove one.
        patch_and_wait_synced(ref, {"spec": {"tags": [
            {"key": "tag1", "value": "newval"},
            {"key": "tag2", "value": "val2"},
        ]}})
        latest = wit.get(template_arn)
        assert sorted(tag.cleaned(latest["Tags"]), key=lambda t: t["Key"]) == [
            {"Key": "tag1", "Value": "newval"},
            {"Key": "tag2", "Value": "val2"},
        ]

        patch_and_wait_synced(ref, {"spec": {"tags": [{"key": "tag2", "value": "val2"}]}})
        assert tag.cleaned(wit.get(template_arn)["Tags"]) == [{"Key": "tag2", "Value": "val2"}]

        # Change, then remove, the attestation policy.
        patch_and_wait_synced(ref, {"spec": {"attestationPolicy": attestation_policy("ack-test-2")}})
        assert wit.get_attestation_policy(template_arn) == json.loads(attestation_policy("ack-test-2"))

        patch_and_wait_synced(ref, {"spec": {"attestationPolicy": None}})
        assert wit.get_attestation_policy(template_arn) is None

        # The template has no Update operation, so its other fields are
        # immutable and rejected at admission.
        with pytest.raises(ApiException) as exc:
            k8s.patch_custom_resource(ref, {"spec": {"pathPattern": "{aws:WorkloadAttestation/aws/eks/Namespace}"}})
        assert exc.value.status == 422

        # Repointing the reference resolves a different immutable provider ARN.
        # The update guard must surface the unsupported delta instead of
        # silently reporting Synced while IAM retains the original provider.
        k8s.patch_custom_resource(ref, {"spec": {"workloadIdentityProviderRef": {
            "from": {"name": alternate_provider_ref.name},
        }}})
        assert k8s.wait_on_condition(ref, "ACK.Terminal", "True")
        assert "immutable fields cannot be changed: [spec.workloadIdentityProviderARN]" in k8s.get_resource_condition(
            ref, "ACK.Terminal",
        )["message"]
        assert wit.get(template_arn)["WorkloadIdentityProviderArn"] == provider_arn

        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
        wit.wait_until_deleted(template_arn)

    def test_immutable_field_removal(self, template):
        (ref, cr) = template
        template_arn = cr["status"]["ackResourceMetadata"]["arn"]

        # An omitted defaulted scope is restored by late initialization.
        patch_and_wait_synced(ref, {"spec": {"resourceScope": None}})
        assert k8s.get_resource(ref)["spec"]["resourceScope"] == "ACCOUNT"

        # ACK's field-level CEL does not reject removing an optional immutable
        # field. The update guard must surface that unsupported delta instead
        # of silently reporting Synced while IAM retains the old value.
        k8s.patch_custom_resource(ref, {"spec": {"pathPrefix": None}})
        assert k8s.wait_on_condition(ref, "ACK.Terminal", "True")
        assert "immutable fields cannot be changed: [spec.pathPrefix]" in k8s.get_resource_condition(
            ref, "ACK.Terminal",
        )["message"]
        assert wit.get(template_arn)["PathPrefix"] == "eks/ack-test"

        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
        wit.wait_until_deleted(template_arn)

    def test_definition_recreation(self, provider, definition_template):
        (_, provider_cr) = provider
        (ref, cr) = definition_template
        provider_arn = provider_cr["status"]["ackResourceMetadata"]["arn"]
        owner_account_id = provider_cr["status"]["ackResourceMetadata"]["ownerAccountID"]
        template_arn = cr["status"]["ackResourceMetadata"]["arn"]

        assert k8s.get_resource_condition(ref, "ACK.ReferencesResolved")["status"] == "True"
        assert cr["spec"]["name"] == ref.name
        # ACK keeps the reference in the persisted spec and resolves its ARN
        # into the in-memory desired resource before each AWS call.
        assert "workloadIdentityProviderARN" not in cr["spec"]
        assert cr["spec"]["description"] == "ACK EKS definition template"
        assert cr["spec"]["pathPrefix"] == "eks/ack-definition"
        assert cr["spec"]["pathPattern"] == EKS_DEFINITION_PATH_PATTERN
        assert cr["spec"]["resourceScope"] == "ACCOUNT"
        assert "templateDefinition" in cr["spec"]

        policy_a = {
            "Version": "2012-10-17",
            "Statement": [{
                "Sid": "OnlyEksWorkload",
                "Effect": "Allow",
                "Principal": {"Service": "pods.eks.amazonaws.com"},
                "Action": "sts:IssueWorkloadIdentityContext",
                "Condition": {"StringEquals": {"aws:SourceAccount": owner_account_id}},
            }],
        }
        assert wit.get_attestation_policy(template_arn) == policy_a
        before = wit.get(template_arn)
        before_template_id = cr["status"]["templateID"]
        assert tag.cleaned(before["Tags"]) == [{"Key": "tag1", "Value": "val1"}]

        # The definition is a one-time creation recipe. Its replacement values
        # cannot change after IAM has rendered the concrete template.
        with pytest.raises(ApiException) as exc:
            k8s.patch_custom_resource(ref, {"spec": {"templateDefinition": {
                "templateDefinitionARN": cr["spec"]["templateDefinition"]["templateDefinitionARN"],
                "replacementValues": {
                    **cr["spec"]["templateDefinition"]["replacementValues"],
                    "PathPrefix": {"values": ["eks/changed"]},
                },
            }}})
        assert exc.value.status == 422

        # A user can replace the definition's initial policy.
        policy_b = attestation_policy("definition-policy-b")
        patch_and_wait_synced(ref, {"spec": {"attestationPolicy": policy_b}})
        assert wit.get_attestation_policy(template_arn) == json.loads(policy_b)

        # If the AWS object disappears while the CR remains, recreate it from
        # the materialized fields and current policy, not from the definition's
        # original policy. The tag patch forces an immediate reconciliation.
        assert wit.delete(template_arn) == "SUCCEEDED"
        patch_and_wait_synced(ref, {"spec": {"tags": [
            {"key": "tag1", "value": "after-recreate"},
        ]}})

        recreated = wit.get(template_arn)
        recreated_cr = k8s.get_resource(ref)
        assert recreated is not None
        assert recreated_cr["status"]["templateID"] != before_template_id
        assert recreated["Name"] == before["Name"]
        assert recreated["WorkloadIdentityProviderArn"] == provider_arn
        assert recreated["Description"] == before["Description"]
        assert recreated["PathPrefix"] == before["PathPrefix"]
        assert recreated["PathPattern"] == before["PathPattern"]
        assert recreated["ResourceScope"] == before["ResourceScope"]
        assert tag.cleaned(recreated["Tags"]) == [
            {"Key": "tag1", "Value": "after-recreate"},
        ]
        assert wit.get_attestation_policy(template_arn) == json.loads(policy_b)
        assert "templateDefinition" in k8s.get_resource(ref)["spec"]

        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
        wit.wait_until_deleted(template_arn)

    def test_organization(self, organization_provider, organization_template):
        (_, provider_cr) = organization_provider
        (ref, cr) = organization_template
        provider_arn = provider_cr["status"]["ackResourceMetadata"]["arn"]
        template_arn = cr["status"]["ackResourceMetadata"]["arn"]
        organization_id = provider_arn.split(":")[4]
        owner_account_id = cr["status"]["ackResourceMetadata"]["ownerAccountID"]

        assert organization_id.startswith("o-")
        assert template_arn.split(":")[4] == organization_id
        assert len(owner_account_id) == 12
        assert owner_account_id.isdigit()
        assert owner_account_id == provider_cr["status"]["ackResourceMetadata"]["ownerAccountID"]
        assert k8s.get_resource_condition(ref, "ACK.ReferencesResolved")["status"] == "True"
        assert cr["spec"]["resourceScope"] == "ORGANIZATION"

        latest = wit.get(template_arn)
        assert latest is not None
        assert latest["Name"] == cr["spec"]["name"]
        assert latest["ResourceScope"] == "ORGANIZATION"
        assert latest["WorkloadIdentityProviderArn"] == provider_arn
        assert latest["Description"] == "ACK e2e organization template"
        assert latest["PathPrefix"] == "eks/ack-org-test"
        assert latest["PathPattern"] == PATH_PATTERN
        assert tag.cleaned(latest["Tags"]) == [{"Key": "tag1", "Value": "val1"}]
        assert wit.get_attestation_policy(template_arn) == json.loads(
            attestation_policy("ack-org-test"),
        )

        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
        wit.wait_until_deleted(template_arn)

    def test_minimal(self, minimal_template):
        (ref, cr) = minimal_template
        template_arn = cr["status"]["ackResourceMetadata"]["arn"]

        # CreateWorkloadIdentityTemplate returns "" for an omitted
        # description; it must not be written into the spec, where it would
        # never match the omitted value GetWorkloadIdentityTemplate returns.
        assert "description" not in cr["spec"]
        assert "attestationPolicy" not in cr["spec"]
        assert "workloadIdentityProviderRef" not in cr["spec"]
        assert wit.get(template_arn)["WorkloadIdentityProviderArn"] == cr["spec"]["workloadIdentityProviderARN"]
        assert wit.get_attestation_policy(template_arn) is None

        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
        wit.wait_until_deleted(template_arn)

    def test_provider_delete_waits_for_templates(self, provider, template):
        (provider_ref, provider_cr) = provider
        (ref, cr) = template
        provider_arn = provider_cr["status"]["ackResourceMetadata"]["arn"]
        template_arn = cr["status"]["ackResourceMetadata"]["arn"]

        # IAM refuses to delete a provider that still has templates, so the
        # provider CR stays and reports the conflict.
        _, deleted = k8s.delete_custom_resource(provider_ref, 2, 10)
        assert not deleted
        k8s.wait_on_condition(provider_ref, CONDITION_TYPE_RECOVERABLE, "True")
        assert "DeleteConflict" in k8s.get_resource_condition(
            provider_ref, CONDITION_TYPE_RECOVERABLE,
        )["message"]
        assert wip.get(provider_arn) is not None

        # Once the template is gone, the controller's next delete retry
        # removes the provider and then its CR.
        _, deleted = k8s.delete_custom_resource(ref, 3, 10)
        assert deleted
        wit.wait_until_deleted(template_arn)
        wip.wait_until_deleted(provider_arn)
        for _ in range(12):
            if not k8s.get_resource_exists(provider_ref):
                break
            time.sleep(10)
        assert not k8s.get_resource_exists(provider_ref)
