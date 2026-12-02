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

"""Utilities for working with WorkloadIdentityProvider resources"""

import datetime
import json
import time

import boto3
import pytest

DEFAULT_WAIT_UNTIL_DELETED_TIMEOUT_SECONDS = 60*2
DEFAULT_WAIT_UNTIL_DELETED_INTERVAL_SECONDS = 5

def client():
    return boto3.client("iam")


def create(name, domain, tags=None):
    """Creates an ACCOUNT-scoped SPIFFE provider directly in IAM and returns
    its ARN."""
    resp = client().create_workload_identity_provider(
        ProviderName=name,
        Scheme="SPIFFE",
        WorkloadIdentityDomain=domain,
        Tags=tags or [],
    )
    return resp["Arn"]


def delete(provider_arn):
    """Deletes the provider directly in IAM and waits until it is gone."""
    c = client()
    try:
        c.delete_workload_identity_provider(WorkloadIdentityProviderArn=provider_arn)
    except c.exceptions.NoSuchEntityException:
        return
    wait_until_deleted(provider_arn)


def get(provider_arn):
    """Returns the GetWorkloadIdentityProvider response, or None if the
    provider does not exist."""
    c = client()
    try:
        return c.get_workload_identity_provider(WorkloadIdentityProviderArn=provider_arn)
    except c.exceptions.NoSuchEntityException:
        return None


def get_resource_policy(provider_arn):
    """Returns the provider's resource policy as a parsed document, or None
    if it has none."""
    c = client()
    try:
        resp = c.get_workload_identity_provider_resource_policy(
            WorkloadIdentityProviderArn=provider_arn,
        )
    except c.exceptions.NoSuchEntityException:
        return None
    # Models that mark the member as a JSON value hand it back parsed.
    doc = resp["PolicyDocument"]
    return json.loads(doc) if isinstance(doc, str) else doc


def organization_iam_resources_enabled():
    """Whether the caller is an organization management account with
    organization-level IAM resources enabled, which ORGANIZATION-scoped
    providers require."""
    c = boto3.client("iam")
    try:
        resp = c.list_organizations_features()
    except Exception:
        return False
    return "OrganizationIamResources" in resp.get("EnabledFeatures", [])


def wait_until_deleted(
        provider_arn: str,
        timeout_seconds: int = DEFAULT_WAIT_UNTIL_DELETED_TIMEOUT_SECONDS,
        interval_seconds: int = DEFAULT_WAIT_UNTIL_DELETED_INTERVAL_SECONDS,
    ) -> None:
    """Waits until the provider is no longer returned from the IAM API.

    Raises:
        pytest.fail upon timeout
    """
    timeout = datetime.datetime.now() + datetime.timedelta(seconds=timeout_seconds)
    while get(provider_arn) is not None:
        if datetime.datetime.now() >= timeout:
            pytest.fail("Timed out waiting for WorkloadIdentityProvider to be deleted in IAM API")
        time.sleep(interval_seconds)
