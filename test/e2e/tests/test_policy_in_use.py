# Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License"). You may
# not use this file except in compliance with the License. A copy of the
# License is located at
#
#	 http://aws.amazon.com/apache2.0/
#
# or in the "license" file accompanying this file. This file is distributed
# on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
# express or implied. See the License for the specific language governing
# permissions and limitations under the License.

"""Integration tests for deleting a Policy that is still in use"""

import json
import time

import pytest

from acktest.k8s import resource as k8s
from acktest.resources import random_suffix_name
from e2e import service_marker, CRD_GROUP, CRD_VERSION, load_resource
from e2e.common.types import POLICY_RESOURCE_PLURAL, ROLE_RESOURCE_PLURAL
from e2e.replacement_values import REPLACEMENT_VALUES
from e2e import policy
from e2e import role

CHECK_WAIT_AFTER_SECONDS = 10
MODIFY_WAIT_AFTER_SECONDS = 20


def _create(plural, resource_file, name, extra_replacements):
    replacements = REPLACEMENT_VALUES.copy()
    replacements.update(extra_replacements)
    data = load_resource(resource_file, additional_replacements=replacements)
    ref = k8s.CustomResourceReference(
        CRD_GROUP, CRD_VERSION, plural, name, namespace="default",
    )
    k8s.create_custom_resource(ref, data)
    cr = k8s.wait_resource_consumed_by_controller(ref)
    assert cr is not None
    return ref


def _recoverable_message(ref):
    cr = k8s.get_resource(ref)
    for c in cr.get('status', {}).get('conditions', []):
        if c['type'] == 'ACK.Recoverable' and c['status'] == 'True':
            return c.get('message', '')
    return ''


@service_marker
class TestPolicyInUse:
    @pytest.mark.parametrize("role_resource,usage", [
        ("role_referring", "attached to 1 "),
        ("role_permissions_boundary", "boundary by 1 "),
    ])
    def test_delete_blocked_while_in_use(self, role_resource, usage):
        policy_name = random_suffix_name("in-use-policy", 24)
        role_name = random_suffix_name("in-use-role", 24)

        policy_ref = _create(
            POLICY_RESOURCE_PLURAL, "policy_simple", policy_name,
            {'POLICY_NAME': policy_name, 'POLICY_DESCRIPTION': "in use policy"},
        )
        cr = k8s.wait_resource_consumed_by_controller(policy_ref)
        time.sleep(CHECK_WAIT_AFTER_SECONDS)
        cr = k8s.get_resource(policy_ref)
        policy_arn = cr['status']['ackResourceMetadata']['arn']
        policy.wait_until_exists(policy_arn)

        # Create a second policy version so there is history to preserve
        new_doc = {
            "Version": "2012-10-17",
            "Statement": [{
                "Effect": "Allow",
                "Action": "s3:ListAllMyBuckets",
                "Resource": "arn:aws:s3:::*",
            }],
        }
        k8s.patch_custom_resource(
            policy_ref, {"spec": {"policyDocument": json.dumps(new_doc)}},
        )
        time.sleep(MODIFY_WAIT_AFTER_SECONDS)
        versions_before = policy.get_version_ids(policy_arn)
        assert len(versions_before) == 2

        role_ref = _create(
            ROLE_RESOURCE_PLURAL, role_resource, role_name,
            {'ROLE_NAME': role_name, 'POLICY_NAME': policy_name},
        )
        role.wait_until_exists(role_name)
        time.sleep(CHECK_WAIT_AFTER_SECONDS)

        # The Policy delete is held while the Role still uses the Policy
        k8s.delete_custom_resource(policy_ref, wait_periods=1, period_length=15)
        time.sleep(CHECK_WAIT_AFTER_SECONDS)
        assert k8s.get_resource_exists(policy_ref)
        assert "policy is in use" in _recoverable_message(policy_ref)
        assert usage in _recoverable_message(policy_ref)
        assert policy.get(policy_arn) is not None
        assert policy.get_version_ids(policy_arn) == versions_before

        # Removing the Role lets the Policy delete complete
        _, deleted = k8s.delete_custom_resource(
            role_ref, wait_periods=3, period_length=10,
        )
        assert deleted
        role.wait_until_deleted(role_name)

        policy.wait_until_deleted(policy_arn)
        assert not k8s.get_resource_exists(policy_ref)
