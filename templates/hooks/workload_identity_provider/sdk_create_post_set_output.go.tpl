	// The resource policy and X.509 signers have their own APIs and are
	// applied by customUpdateWorkloadIdentityProvider on the requeue.
	if ko.Spec.PolicyDocument != nil || x509Managed(&resource{ko}) {
		ackcondition.SetSynced(&resource{ko}, corev1.ConditionFalse, aws.String(secondarySyncPendingMessage), nil)
	}
