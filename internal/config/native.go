package config

// Secret types of a native stack. env sets an environment variable named by
// target; credential leaves the value as the file $CREDENTIALS_DIRECTORY/<target>.
const (
	NativeSecretEnv        = "env"
	NativeSecretCredential = "credential"
)
