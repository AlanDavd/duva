// Package config loads duva.yaml and provides the ${ENV} expanding YAML decoder
// shared with contract files.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	HTTP struct {
		BaseURL string            `yaml:"base_url"`
		Timeout time.Duration     `yaml:"timeout"`
		Headers map[string]string `yaml:"headers"` // sent on every request; a test's own headers win
	} `yaml:"http"`
	GRPC struct {
		Address  string            `yaml:"address"`
		TLS      bool              `yaml:"tls"`
		Timeout  time.Duration     `yaml:"timeout"`
		Metadata map[string]string `yaml:"metadata"` // sent on every call; a test's own metadata wins
		// Where method descriptors come from: proto_files and/or
		// descriptor_sets, or reflection alone.
		ProtoPaths     []string `yaml:"proto_paths"`
		ProtoFiles     []string `yaml:"proto_files"`
		DescriptorSets []string `yaml:"descriptor_sets"`
		Reflection     bool     `yaml:"reflection"`
	} `yaml:"grpc"`
	Auth struct {
		OAuth2 *OAuth2 `yaml:"oauth2"`
	} `yaml:"auth"`
	Defaults struct {
		Strict  bool `yaml:"strict"`
		Retries int  `yaml:"retries"` // extra attempts for a failing test
	} `yaml:"defaults"`

	// Secrets are the ${ENV} values used in headers, metadata or OAuth2
	// credentials, for masking in reports. URLs and addresses stay readable.
	Secrets []string `yaml:"-"`
}

// OAuth2 is the client-credentials grant. The token is sent as
// "Authorization: Bearer <token>" on every HTTP request and gRPC call.
type OAuth2 struct {
	TokenURL     string   `yaml:"token_url"`
	ClientID     string   `yaml:"client_id"`
	ClientSecret string   `yaml:"client_secret"`
	Scopes       []string `yaml:"scopes"`
	Audience     string   `yaml:"audience"` // optional, for providers that need it (Auth0)
}

const defaultTimeout = 10 * time.Second

// Load reads the config file. If env is set, environments.<env> is deep-merged
// over the top level first, so only the chosen environment's ${VARS} must be
// set. proto_paths and descriptor_sets are resolved relative to the file.
func Load(path, env string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := selectEnv(&root, env); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var c Config
	envValues, err := decodeNode(&root, &c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Secrets = c.credentials(envValues)
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.HTTP.Timeout == 0 {
		c.HTTP.Timeout = defaultTimeout
	}
	if c.GRPC.Timeout == 0 {
		c.GRPC.Timeout = defaultTimeout
	}
	dir := filepath.Dir(path)
	for _, paths := range [][]string{c.GRPC.ProtoPaths, c.GRPC.DescriptorSets} {
		for i, p := range paths {
			if !filepath.IsAbs(p) {
				paths[i] = filepath.Join(dir, p)
			}
		}
	}
	return &c, nil
}

func (c *Config) credentials(envValues []string) []string {
	var creds []string
	for _, m := range []map[string]string{c.HTTP.Headers, c.GRPC.Metadata} {
		for _, v := range m {
			creds = append(creds, v)
		}
	}
	if o := c.Auth.OAuth2; o != nil {
		creds = append(creds, o.ClientID, o.ClientSecret)
	}
	var out []string
	for _, v := range envValues {
		for _, cred := range creds {
			if v != "" && strings.Contains(cred, v) {
				out = append(out, v)
				break
			}
		}
	}
	return out
}

func (c *Config) validate() error {
	if c.Defaults.Retries < 0 || c.Defaults.Retries > 10 {
		return errors.New("defaults.retries must be between 0 and 10")
	}
	if c.GRPC.Reflection && len(c.GRPC.ProtoFiles)+len(c.GRPC.DescriptorSets) > 0 {
		return errors.New("grpc.reflection can't be combined with proto_files or descriptor_sets")
	}
	if o := c.Auth.OAuth2; o != nil {
		if o.TokenURL == "" || o.ClientID == "" || o.ClientSecret == "" {
			return errors.New("auth.oauth2 needs token_url, client_id and client_secret")
		}
		if err := secureURL(o.TokenURL); err != nil {
			return fmt.Errorf("auth.oauth2.token_url: %w", err)
		}
	}
	return nil
}

// secureURL requires https, except for loopback hosts (local token servers
// and tests), because the client secret is sent in the request.
func secureURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q is not an absolute URL", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); u.Scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return errors.New("must use https (the client secret is sent to it); http is allowed only for localhost")
}

// selectEnv removes the top-level "environments" key and, if env is set,
// merges environments.<env> over the document.
func selectEnv(root *yaml.Node, env string) error {
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		if env != "" {
			return fmt.Errorf("environment %q not found: no environments defined", env)
		}
		return nil
	}
	doc := root.Content[0]
	var envs *yaml.Node
	for i := 0; i < len(doc.Content); i += 2 {
		if doc.Content[i].Value == "environments" {
			envs = doc.Content[i+1]
			doc.Content = slices.Delete(doc.Content, i, i+2)
			break
		}
	}
	if env == "" {
		return nil
	}
	var names []string
	if envs != nil && envs.Kind == yaml.MappingNode {
		for i := 0; i < len(envs.Content); i += 2 {
			if envs.Content[i].Value == env {
				merge(doc, envs.Content[i+1])
				return nil
			}
			names = append(names, envs.Content[i].Value)
		}
	}
	return fmt.Errorf("environment %q not found (defined: %v)", env, names)
}

// merge deep-merges mapping src into mapping dst; anything else replaces.
func merge(dst, src *yaml.Node) {
	if src.Kind != yaml.MappingNode {
		*dst = *src
		return
	}
	for i := 0; i < len(src.Content); i += 2 {
		k, v := src.Content[i], src.Content[i+1]
		found := false
		for j := 0; j < len(dst.Content); j += 2 {
			if dst.Content[j].Value == k.Value {
				if d := dst.Content[j+1]; d.Kind == yaml.MappingNode && v.Kind == yaml.MappingNode {
					merge(d, v)
				} else {
					dst.Content[j+1] = v
				}
				found = true
				break
			}
		}
		if !found {
			dst.Content = append(dst.Content, k, v)
		}
	}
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
	return decodeNode(&root, out)
}

func decodeNode(root *yaml.Node, out any) (secrets []string, err error) {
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
	walk(root)
	if len(missing) > 0 {
		return nil, fmt.Errorf("environment variable(s) not set: %v", missing)
	}
	if root.Kind == 0 { // empty document
		return secrets, nil
	}
	// Re-encode and decode with KnownFields so typos in keys are rejected.
	expanded, err := yaml.Marshal(root)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(expanded))
	dec.KnownFields(true)
	return secrets, dec.Decode(out)
}
