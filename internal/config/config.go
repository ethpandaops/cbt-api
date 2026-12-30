package config

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

// Config holds the application configuration.
type Config struct {
	Server     ServerConfig     `mapstructure:"server"`
	ClickHouse ClickHouseConfig `mapstructure:"clickhouse"`
	Proto      ProtoConfig      `mapstructure:"proto"`
	API        APIConfig        `mapstructure:"api"`
	Telemetry  TelemetryConfig  `mapstructure:"telemetry"`
	Headers    HeadersConfig    `mapstructure:"headers"`
	Auth       AuthConfig       `mapstructure:"auth"`
}

// AuthConfig says which OIDC tokens open the endpoints of private tables. All fields are required to serve them.
type AuthConfig struct {
	Issuer   string   `mapstructure:"issuer"`
	JWKSURL  string   `mapstructure:"jwks_url"`
	ClientID string   `mapstructure:"client_id"` // The audience a token must be issued for
	Groups   []string `mapstructure:"groups"`    // A token needs one of these in its groups claim
}

// ProtoConfig holds Protocol Buffer generation configuration.
type ProtoConfig struct {
	OutputDir       string `mapstructure:"output_dir"`
	Package         string `mapstructure:"package"`
	GoPackage       string `mapstructure:"go_package"`
	IncludeComments bool   `mapstructure:"include_comments"`
}

// APIConfig holds API exposure configuration.
type APIConfig struct {
	BasePath       string   `mapstructure:"base_path"`
	ExposePrefixes []string `mapstructure:"expose_prefixes"`
	Exclude        []string `mapstructure:"exclude"`
}

// ServerConfig holds server-specific configuration.
type ServerConfig struct {
	Port        int    `mapstructure:"port"`
	MetricsPort int    `mapstructure:"metrics_port"`
	Host        string `mapstructure:"host"`

	// HTTP server timeouts
	ReadHeaderTimeout time.Duration `mapstructure:"read_header_timeout"`
	ReadTimeout       time.Duration `mapstructure:"read_timeout"`
	WriteTimeout      time.Duration `mapstructure:"write_timeout"`
	IdleTimeout       time.Duration `mapstructure:"idle_timeout"`
}

// ClickHouseConfig holds ClickHouse database configuration.
type ClickHouseConfig struct {
	DSN       string               `mapstructure:"dsn"`
	Database  string               `mapstructure:"database"`
	UseFinal  bool                 `mapstructure:"use_final"`
	Discovery TableDiscoveryConfig `mapstructure:"discovery"`
	Private   PrivateConfig        `mapstructure:"private"`

	// Connection pool settings
	MaxOpenConns    int           `mapstructure:"max_open_conns"`
	MaxIdleConns    int           `mapstructure:"max_idle_conns"`
	ConnMaxLifetime time.Duration `mapstructure:"conn_max_lifetime"`

	// Timeouts
	DialTimeout      time.Duration `mapstructure:"dial_timeout"`
	ReadTimeout      time.Duration `mapstructure:"read_timeout"`
	WriteTimeout     time.Duration `mapstructure:"write_timeout"`
	MaxExecutionTime int           `mapstructure:"max_execution_time"`

	// Read limits: a query that would read more rows or bytes fails, and the API returns a 400.
	// 0 disables a limit.
	MaxRowsToRead  uint64 `mapstructure:"max_rows_to_read"`
	MaxBytesToRead uint64 `mapstructure:"max_bytes_to_read"`

	// TLS settings
	InsecureSkipVerify bool `mapstructure:"insecure_skip_verify"`
}

// PrivateConfig is where the private tables are and the login that reads them. Other settings are shared.
type PrivateConfig struct {
	DSN      string `mapstructure:"dsn"`
	Database string `mapstructure:"database"`
}

// TableDiscoveryConfig holds table discovery configuration for proto generation.
type TableDiscoveryConfig struct {
	Prefixes []string `mapstructure:"prefixes"`
	Exclude  []string `mapstructure:"exclude"`
}

// TelemetryConfig holds OpenTelemetry configuration.
type TelemetryConfig struct {
	Enabled bool `mapstructure:"enabled"`

	// OTLP exporter settings
	Endpoint string            `mapstructure:"endpoint"` // e.g., "tempo.example.com:443"
	Insecure bool              `mapstructure:"insecure"` // Use insecure connection (dev only)
	Headers  map[string]string `mapstructure:"headers"`  // Auth headers (e.g., Authorization: Bearer <token>)

	// Service identification
	ServiceName    string `mapstructure:"service_name"`    // e.g., "cbt-api"
	ServiceVersion string `mapstructure:"service_version"` // e.g., "1.0.0"
	Environment    string `mapstructure:"environment"`     // e.g., "mainnet", "sepolia"

	// Sampling configuration
	SampleRate         float64 `mapstructure:"sample_rate"`          // 0.0 to 1.0 (e.g., 0.1 = 10%)
	AlwaysSampleErrors bool    `mapstructure:"always_sample_errors"` // Always sample requests with status >= 400

	// Export settings
	ExportTimeout   time.Duration `mapstructure:"export_timeout"`    // OTLP export timeout
	ExportBatchSize int           `mapstructure:"export_batch_size"` // Batch size for span processor
}

// HeadersConfig configures HTTP header policies for endpoints.
type HeadersConfig struct {
	Policies []HeaderPolicy `mapstructure:"policies"`
}

// HeaderPolicy defines headers to apply to requests matching a path pattern.
type HeaderPolicy struct {
	Name        string            `mapstructure:"name"`         // Policy name for logging/debugging
	PathPattern string            `mapstructure:"path_pattern"` // Regex pattern to match request paths
	Headers     map[string]string `mapstructure:"headers"`      // Headers to set (key: value)
}

// Load loads configuration from file and environment variables.
// ${VAR} and ${VAR:-default} in the file are replaced with environment variable values.
func Load(configFile string) (*Config, error) {
	viper.SetConfigFile(configFile)
	viper.SetEnvPrefix("XATU_CBT_API")
	viper.AutomaticEnv()

	// Server defaults
	viper.SetDefault("server.port", 8080)
	viper.SetDefault("server.metrics_port", 9090)
	viper.SetDefault("server.host", "0.0.0.0")
	viper.SetDefault("server.read_header_timeout", 10*time.Second)
	viper.SetDefault("server.read_timeout", 30*time.Second)
	viper.SetDefault("server.write_timeout", 30*time.Second)
	viper.SetDefault("server.idle_timeout", 120*time.Second)

	// ClickHouse defaults
	viper.SetDefault("clickhouse.max_open_conns", 10)
	viper.SetDefault("clickhouse.max_idle_conns", 5)
	viper.SetDefault("clickhouse.conn_max_lifetime", 60*time.Second)
	viper.SetDefault("clickhouse.dial_timeout", 10*time.Second)
	viper.SetDefault("clickhouse.read_timeout", 30*time.Second)
	viper.SetDefault("clickhouse.write_timeout", 30*time.Second)
	viper.SetDefault("clickhouse.max_execution_time", 20)
	viper.SetDefault("clickhouse.max_rows_to_read", 1_000_000_000)
	viper.SetDefault("clickhouse.max_bytes_to_read", 64<<30)
	viper.SetDefault("clickhouse.use_final", false)
	viper.SetDefault("clickhouse.insecure_skip_verify", false)

	// Proto defaults
	viper.SetDefault("proto.output_dir", "./pkg/proto/clickhouse")
	viper.SetDefault("proto.package", "cbt.v1")
	viper.SetDefault("proto.go_package", "github.com/ethpandaops/cbt-api/pkg/proto/clickhouse")
	viper.SetDefault("proto.include_comments", true)

	// API defaults
	viper.SetDefault("api.base_path", "/api/v1")
	viper.SetDefault("api.expose_prefixes", []string{"fct"})

	// Telemetry defaults
	viper.SetDefault("telemetry.enabled", false)
	viper.SetDefault("telemetry.service_name", "cbt-api")
	viper.SetDefault("telemetry.service_version", "unknown")
	viper.SetDefault("telemetry.environment", "unknown")
	viper.SetDefault("telemetry.sample_rate", 0.1)
	viper.SetDefault("telemetry.always_sample_errors", true)
	viper.SetDefault("telemetry.export_timeout", 10*time.Second)
	viper.SetDefault("telemetry.export_batch_size", 512)
	viper.SetDefault("telemetry.insecure", false)

	data, err := os.ReadFile(configFile)
	if err != nil {
		return nil, err
	}

	if bytes.Contains(data, []byte("${")) {
		data, err = substituteEnvVars(data)
		if err != nil {
			return nil, err
		}

		viper.SetConfigType("yaml")
	}

	if err := viper.ReadConfig(bytes.NewReader(data)); err != nil {
		return nil, err
	}

	var cfg Config
	if err := viper.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	return &cfg, nil
}

var envVarPattern = regexp.MustCompile(`\$\{([^}:]+)(:-([^}]*))?\}`)

// substituteEnvVars replaces ${VAR} and ${VAR:-default} in the scalar values of a YAML document
// and returns the document re-encoded, so a substituted value is never parsed as YAML.
// A substituted value is always encoded as a string, quoted or not, so a secret such as true or 0x1F
// keeps its exact text; viper's weak decoding still turns port: ${PORT} into an int field.
// Keys and comments are left unchanged. ${VAR} with VAR unset or empty is an error.
func substituteEnvVars(data []byte) ([]byte, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}

	var missing []string

	substituteNode(&root, &missing)

	if len(missing) > 0 {
		return nil, fmt.Errorf("config references unset or empty environment variables: %s", strings.Join(missing, ", "))
	}

	return yaml.Marshal(&root)
}

func substituteNode(node *yaml.Node, missing *[]string) {
	switch node.Kind {
	case yaml.ScalarNode:
		expanded := envVarPattern.ReplaceAllStringFunc(node.Value, func(match string) string {
			parts := envVarPattern.FindStringSubmatch(match)

			if value := os.Getenv(parts[1]); value != "" {
				return value
			}

			if parts[2] == "" && !slices.Contains(*missing, parts[1]) {
				*missing = append(*missing, parts[1])
			}

			return parts[3]
		})
		if expanded == node.Value {
			return
		}

		node.Value = expanded
	case yaml.MappingNode:
		for i := 1; i < len(node.Content); i += 2 {
			substituteNode(node.Content[i], missing)
		}
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			substituteNode(child, missing)
		}
	}
}
