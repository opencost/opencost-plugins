package config

type FastlyConfig struct {
	APIToken string `json:"fastly_api_token"`
	LogLevel string `json:"log_level"`
}
