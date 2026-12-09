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

"""Utilities for working with WorkloadIdentityTemplate resources"""

import datetime
import json
import time

import pytest

from e2e.workload_identity_provider import client

DEFAULT_WAIT_UNTIL_DELETED_TIMEOUT_SECONDS = 60*2
DEFAULT_WAIT_UNTIL_DELETED_INTERVAL_SECONDS = 5


def get(template_arn):
    """Returns the GetWorkloadIdentityTemplate response, or None if the
    template does not exist."""
    c = client()
    try:
        return c.get_workload_identity_template(WorkloadIdentityTemplateArn=template_arn)
    except c.exceptions.NoSuchEntityException:
        return None


def get_attestation_policy(template_arn):
    """Returns the template's attestation policy as a parsed document, or
    None if it has none."""
    c = client()
    try:
        resp = c.get_workload_identity_template_attestation_policy(
            WorkloadIdentityTemplateArn=template_arn,
        )
    except c.exceptions.NoSuchEntityException:
        return None
    # Models that mark the member as a JSON value hand it back parsed.
    doc = resp["AttestationPolicy"]
    return json.loads(doc) if isinstance(doc, str) else doc


def delete(template_arn):
    """Deletes a template directly and returns IAM's deletion status."""
    return client().delete_workload_identity_template(
        WorkloadIdentityTemplateArn=template_arn,
    )["Status"]


def wait_until_deleted(
        template_arn: str,
        timeout_seconds: int = DEFAULT_WAIT_UNTIL_DELETED_TIMEOUT_SECONDS,
        interval_seconds: int = DEFAULT_WAIT_UNTIL_DELETED_INTERVAL_SECONDS,
    ) -> None:
    """Waits until the template is no longer returned from the IAM API.

    Raises:
        pytest.fail upon timeout
    """
    timeout = datetime.datetime.now() + datetime.timedelta(seconds=timeout_seconds)
    while get(template_arn) is not None:
        if datetime.datetime.now() >= timeout:
            pytest.fail("Timed out waiting for WorkloadIdentityTemplate to be deleted in IAM API")
        time.sleep(interval_seconds)
