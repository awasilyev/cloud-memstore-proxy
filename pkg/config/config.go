package config

import "time"

// InstanceType represents the type of Memorystore instance
type InstanceType string

const (
	InstanceTypeValkey InstanceType = "valkey"
	InstanceTypeRedis  InstanceType = "redis"
)

// Config holds the configuration for the proxy
type Config struct {
	InstanceName  string
	InstanceType  InstanceType
	LocalAddr     string
	StartPort     int
	HealthPort    int
	APITimeout    int // Timeout for GCP API calls in seconds
	Verbose       bool
	TLSSkipVerify bool
	Tracing       bool          // Enable tracing mode to log all Redis protocol commands
	RefreshWait   time.Duration // Maximum wait for topology recovery before TRYAGAIN; zero disables waiting.
}

// NewConfig creates a new configuration with default values
func NewConfig() *Config {
	return &Config{
		InstanceType:  InstanceTypeValkey, // Default to Valkey
		LocalAddr:     "127.0.0.1",
		StartPort:     6379,
		HealthPort:    8080,
		APITimeout:    30, // 30 seconds default for API calls
		Verbose:       false,
		TLSSkipVerify: false, // Verify against the instance CA from the Memorystore API
		Tracing:       false,
		RefreshWait:   time.Second,
	}
}
