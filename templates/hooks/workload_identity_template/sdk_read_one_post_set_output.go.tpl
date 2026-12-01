	if policy, err := rm.getAttestationPolicy(ctx, &resource{ko}); err != nil {
		return nil, err
	} else {
		ko.Spec.AttestationPolicy = policy
	}
