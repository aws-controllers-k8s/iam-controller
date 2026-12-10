	// IAM refuses to delete a policy that is attached to a user, group or role,
	// or used as a permissions boundary. Check the counts from the GetPolicy
	// call that preceded this delete before touching any policy version, so a
	// delete that cannot succeed does not destroy the version history.
	if err = rm.checkPolicyNotInUse(r); err != nil {
		return r, err
	}

	// This is to avoid the following error:
	//
	// DeleteConflict: This policy has more than one version. Before you delete a
	// policy, you must delete the policy's versions. The default version is
	// deleted with the policy.
	if err = rm.deleteNonDefaultPolicyVersions(ctx, r); err != nil {
		return r, err
	}
