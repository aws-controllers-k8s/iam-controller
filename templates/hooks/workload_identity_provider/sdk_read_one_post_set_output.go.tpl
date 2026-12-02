	if policy, err := rm.getResourcePolicy(ctx, &resource{ko}); err != nil {
		return nil, err
	} else {
		ko.Spec.PolicyDocument = policy
	}
	// Get omits retired X.509 entries, which still occupy their slot and
	// block provider deletion, so the X.509 list comes from List.
	if signers, err := rm.listX509Signers(ctx, (*string)(ko.Status.ACKResourceMetadata.ARN)); err != nil {
		return nil, err
	} else if len(signers) > 0 || ko.Status.OutboundSigners != nil {
		if ko.Status.OutboundSigners == nil {
			ko.Status.OutboundSigners = &svcapitypes.WorkloadIdentityOutboundSigners{}
		}
		ko.Status.OutboundSigners.X509 = signers
	}
