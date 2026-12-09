// Package config loads duva.yaml and provides the ${ENV} expanding YAML decoder
// shared with contract files.
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	HTTP struct {
		BaseURL string        `yaml:"base_url"`
		Timeout time.Duration `yaml:"timeout"`
	} `yaml:"http"`
	GRPC struct {
		Address    string        `yaml:"address"`
		TLS        bool          `yaml:"tls"`
		Timeout    time.Duration `yaml:"timeout"`
		ProtoPaths []string      `yaml:"proto_paths"`
		ProtoFiles []string      `yaml:"proto_files"`
	} `yaml:"grpc"`
	Defaults struct {
		Strict  bool `yaml:"strict"`
		Retries int  `yaml:"retries"` // extra attempts for a failing test
	} `yaml:"defaults"`
}

const defaultTimeout = 10 * time.Second

// Load reads the config file. proto_paths are resolved relative to its directory.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if _, err := Decode(data, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.HTTP.Timeout == 0 {
		c.HTTP.Timeout = defaultTimeout
	}
	if c.GRPC.Timeout == 0 {
		c.GRPC.Timeout = defaultTimeout
	}
	if c.Defaults.Retries < 0 || c.Defaults.Retries > 10 {
		return nil, fmt.Errorf("%s: defaults.retries must be between 0 and 10", path)
	}
	dir := filepath.Dir(path)
	for i, p := range c.GRPC.ProtoPaths {
		if !filepath.IsAbs(p) {
			c.GRPC.ProtoPaths[i] = filepath.Join(dir, p)
		}
	}
	return &c, nil
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Decode parses YAML into out after replacing ${VAR} in every scalar value with
// the environment variable. Unset variables and unknown fields are errors.
// It returns the substituted values so reports can mask them.
//
// Expansion happens on the parsed node tree, not the raw text, so a value
// containing YAML syntax (":", "#", quotes) can't change the document structure.
func Decode(data []byte, out any) (secrets []string, err error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	var missing []string
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode {
			n.Value = envRef.ReplaceAllStringFunc(n.Value, func(m string) string {
				name := m[2 : len(m)-1]
				v, ok := os.LookupEnv(name)
				if !ok {
					missing = append(missing, name)
				}
				secrets = append(secrets, v)
				return v
			})
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(&root)
	if len(missing) > 0 {
		return nil, fmt.Errorf("environment variable(s) not set: %v", missing)
	}
	if root.Kind == 0 { // empty document
		return secrets, nil
	}
	// Re-encode and decode with KnownFields so typos in keys are rejected.
	expanded, err := yaml.Marshal(&root)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(expanded))
	dec.KnownFields(true)
	return secrets, dec.Decode(out)
}
