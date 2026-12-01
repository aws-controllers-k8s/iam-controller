	// Adoption by name: without an ARN, the policy is looked up by the ARN
	// derived from name and path (see withARNFromName). Without a path, "/"
	// is used, so a policy outside "/" needs "path" in the adoption fields.
	if fields["arn"] == "" {
		name := fields["name"]
		if name == "" {
			return ackerrors.NewTerminalError(fmt.Errorf("required field missing: arn or name"))
		}
		r.ko.Spec.Name = &name
		if path := fields["path"]; path != "" {
			r.ko.Spec.Path = &path
		}
		return nil
	}
