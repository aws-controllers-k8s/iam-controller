	// IAM refuses DeleteWorkloadIdentityProvider while any X.509 entry,
	// retired ones included, remains.
	if err := rm.removeAllX509Signers(ctx, r); err != nil {
		return r, err
	}
