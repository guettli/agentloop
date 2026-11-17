package k8s

// Worker-level shorthands the secrets and overlay tests were written against.
// Production code selects levels via secretAudience (podspec.go).

// envSecretLevels returns the "-env" family levels — delivered via envFrom only.
func envSecretLevels(loopName string, issueNumber int) []secretLevel {
	return conventionLevels(loopName, issueNumber, envSuffix)
}

// injectSecretEnvFrom injects the worker levels for loopName/issueNumber.
func injectSecretEnvFrom(spec PodSpec, loopName string, issueNumber int) PodSpec {
	return injectSecretEnvFromLevels(spec, envSecretLevels(loopName, issueNumber))
}

// injectSecretVolume injects the worker levels for loopName/issueNumber.
func injectSecretVolume(spec PodSpec, loopName string, issueNumber int) PodSpec {
	return injectSecretVolumeLevels(spec, fileSecretLevels(loopName, issueNumber))
}
