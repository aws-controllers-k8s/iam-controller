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

"""Service-affiliated AWS Private CA certificate authorities for the
WorkloadIdentityProvider X.509 signer tests."""

import datetime
import time
from dataclasses import dataclass
from typing import Optional

import boto3
import pytest

from acktest.bootstrapping.acmpca import PrivateCertificateAuthority, ROOT_CA_VALIDITY_DAYS

# IAM only accepts X.509 signer CAs affiliated with Workload Identity.
IAM_WORKLOAD_IDENTITY = "IAM_WORKLOAD_IDENTITY"

# Private CA creates IAM_WORKLOAD_IDENTITY CAs only in the region IAM reads
# them from.
IAM_SIGNER_CA_REGION = "us-east-1"

SIGNING_ALGORITHMS = {
    "RSA_2048": "SHA256WITHRSA",
    "RSA_3072": "SHA256WITHRSA",
    "RSA_4096": "SHA256WITHRSA",
    "EC_prime256v1": "SHA256WITHECDSA",
    "EC_secp384r1": "SHA384WITHECDSA",
    "EC_secp521r1": "SHA512WITHECDSA",
}

DEFAULT_ASSOCIATION_TIMEOUT_SECONDS = 60*2
DEFAULT_ASSOCIATION_INTERVAL_SECONDS = 5


def client(region_name=IAM_SIGNER_CA_REGION):
    # TODO: move key_algorithm, usage_mode, service_affiliation_code and
    # region_name into acktest's PrivateCertificateAuthority.
    return boto3.client("acm-pca", region_name=region_name)


@dataclass
class ServiceAffiliatedCertificateAuthority(PrivateCertificateAuthority):
    """An ACTIVE root CA affiliated with a service, by default IAM Workload
    Identity in the region IAM reads X.509 signer CAs from.

    Extends acktest's PrivateCertificateAuthority with the key algorithm,
    usage mode, service affiliation and region. Cleanup is inherited.
    """
    key_algorithm: str = "RSA_2048"
    # Private CA accepts a service affiliation only with this usage mode.
    usage_mode: Optional[str] = "SERVICE_AFFILIATED"
    service_affiliation_code: Optional[str] = IAM_WORKLOAD_IDENTITY
    region_name: str = IAM_SIGNER_CA_REGION

    @property
    def region(self):
        return self.region_name

    @property
    def acmpca_client(self):
        return client(self.region_name)

    @property
    def ca_id(self):
        return self.arn.split("/")[-1]

    def bootstrap(self):
        """Creates the root CA, installs its self-signed certificate and waits
        for it to become ACTIVE."""
        # Skip PrivateCertificateAuthority.bootstrap, whose create call has
        # no service affiliation, but keep the subresource handling.
        super(PrivateCertificateAuthority, self).bootstrap()
        signing_algorithm = SIGNING_ALGORITHMS[self.key_algorithm]
        params = {
            "CertificateAuthorityConfiguration": {
                "KeyAlgorithm": self.key_algorithm,
                "SigningAlgorithm": signing_algorithm,
                "Subject": {"CommonName": self.common_name},
            },
            "RevocationConfiguration": {
                "CrlConfiguration": {"Enabled": False},
                "OcspConfiguration": {"Enabled": False},
            },
            "CertificateAuthorityType": "ROOT",
        }
        if self.usage_mode:
            params["UsageMode"] = self.usage_mode
        if self.service_affiliation_code:
            params["ServiceAffiliation"] = {"ServiceAffiliationCode": self.service_affiliation_code}

        c = self.acmpca_client
        self.arn = c.create_certificate_authority(**params)["CertificateAuthorityArn"]
        c.get_waiter("certificate_authority_csr_created").wait(CertificateAuthorityArn=self.arn)
        csr = c.get_certificate_authority_csr(CertificateAuthorityArn=self.arn)["Csr"]

        partition = self.arn.split(":")[1]
        issued = c.issue_certificate(
            CertificateAuthorityArn=self.arn,
            Csr=csr,
            SigningAlgorithm=signing_algorithm,
            TemplateArn=f"arn:{partition}:acm-pca:::template/RootCACertificate/V1",
            Validity={"Value": ROOT_CA_VALIDITY_DAYS, "Type": "DAYS"},
        )["CertificateArn"]
        c.get_waiter("certificate_issued").wait(CertificateAuthorityArn=self.arn, CertificateArn=issued)
        certificate = c.get_certificate(CertificateAuthorityArn=self.arn, CertificateArn=issued)["Certificate"]
        c.import_certificate_authority_certificate(CertificateAuthorityArn=self.arn, Certificate=certificate)


def associated_resources(ca_arn):
    """Returns the ARNs of the resources associated with the CA."""
    c = client(ca_arn.split(":")[3])
    arns = []
    params = {"CertificateAuthorityArn": ca_arn}
    while True:
        resp = c.list_certificate_authority_associations(**params)
        arns += [a["AssociatedResourceArn"] for a in resp.get("Associations", [])]
        if not resp.get("NextToken"):
            return arns
        params["NextToken"] = resp["NextToken"]


def wait_until_associated(
        ca_arn: str,
        resource_arn: str,
        associated: bool,
        timeout_seconds: int = DEFAULT_ASSOCIATION_TIMEOUT_SECONDS,
        interval_seconds: int = DEFAULT_ASSOCIATION_INTERVAL_SECONDS,
    ) -> None:
    """Waits until the CA's associations do (or no longer) include the
    resource.

    Raises:
        pytest.fail upon timeout
    """
    timeout = datetime.datetime.now() + datetime.timedelta(seconds=timeout_seconds)
    while (resource_arn in associated_resources(ca_arn)) != associated:
        if datetime.datetime.now() >= timeout:
            state = "associated with" if associated else "released from"
            pytest.fail(f"Timed out waiting for {resource_arn} to be {state} {ca_arn}")
        time.sleep(interval_seconds)
