	// Requeue after Delete so the runtime verifies through ReadOne that the
	// provider is no longer visible before releasing the finalizer.
	if err == nil {
		return r, ackrequeue.NeededAfter(
			errors.New(deletionVerificationPendingMessage), deletionVerificationInterval,
		)
	}
