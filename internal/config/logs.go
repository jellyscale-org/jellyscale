package config

// Logs is the logging configuration read from the shared configuration file.
type Logs struct {
	Detailed bool
}

func logsKeys() []key {
	return []key{{
		name:  "logs.detailed",
		rule:  "true or false",
		valid: validBool,
	}}
}

func validBool(value string) bool {
	return value == "true" || value == "false"
}
