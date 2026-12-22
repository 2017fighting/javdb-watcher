package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ValidationError is one reason configuration was refused. Field names the
// yaml path or environment variable so the operator can fix it directly.
type ValidationError struct {
	Field  string
	Reason string
}

type JavDBConfig struct {
	ListID string
}

type Subscription struct {
	ID   string
	Note string
}

type QBTConfig struct {
	URL      string
	Username string
	Category string
}

type MTeamConfig struct {
	Enabled bool
}

type LoopConfig struct {
	Poll         time.Duration
	Subscription time.Duration
	MaxPerRound  int
}

type HTTPConfig struct {
	MetricsListen string
}

type LogConfig struct {
	Level  string
	Format string
}

type Config struct {
	JavDB         JavDBConfig
	Subscriptions []Subscription
	QBT           QBTConfig
	MTeam         MTeamConfig
	Loop          LoopConfig
	HTTP          HTTPConfig
	Log           LogConfig

	JavDBToken  string
	DatabaseURL string
	QBTPassword string
	MTeamAPIKey string
}

var (
	topLevelKeys = map[string]bool{
		"javdb": true, "subscriptions": true, "qbt": true, "mteam": true,
		"loop": true, "http": true, "log": true,
	}
	nestedKeys = map[string]map[string]bool{
		"javdb": {"list_id": true},
		"qbt":   {"url": true, "username": true, "category": true},
		"mteam": {"enabled": true},
		"loop":  {"poll": true, "subscription": true, "max_per_round": true},
		"http":  {"metrics_listen": true},
		"log":   {"level": true, "format": true},
	}
	subscriptionKeys = map[string]bool{"id": true, "note": true}
	secretKeyNames   = map[string]bool{
		"token": true, "password": true, "api_key": true, "database_url": true, "dsn": true,
	}
)

func Load(path string, lookupEnv func(string) (string, bool)) (Config, []ValidationError) {
	cfg := Config{
		QBT:  QBTConfig{Category: "jav"},
		Loop: LoopConfig{Poll: 15 * time.Minute, Subscription: 15 * time.Minute, MaxPerRound: 10},
		HTTP: HTTPConfig{MetricsListen: ":9108"},
		Log:  LogConfig{Level: "info", Format: "json"},
	}
	var errs []ValidationError

	data, err := os.ReadFile(path)
	if err != nil {
		errs = append(errs, ValidationError{Field: "config", Reason: fmt.Sprintf("cannot read config file: %v", err)})
	} else {
		errs = append(errs, validateYAML(data)...)
	}

	cfg.JavDBToken = envValue(lookupEnv, "JW_JAVDB_TOKEN")
	cfg.DatabaseURL = envValue(lookupEnv, "JW_DATABASE_URL")
	cfg.QBTPassword = envValue(lookupEnv, "JW_QBT_PASSWORD")
	cfg.MTeamAPIKey = envValue(lookupEnv, "JW_MTEAM_API_KEY")

	for _, required := range []struct {
		name  string
		value string
	}{
		{"JW_JAVDB_TOKEN", cfg.JavDBToken},
		{"JW_DATABASE_URL", cfg.DatabaseURL},
	} {
		if strings.TrimSpace(required.value) == "" {
			errs = append(errs, ValidationError{
				Field:  required.name,
				Reason: "required environment variable is missing",
			})
		}
	}

	return cfg, errs
}

func validateYAML(data []byte) []ValidationError {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return []ValidationError{{Field: "config", Reason: fmt.Sprintf("cannot parse config.yaml: %v", err)}}
	}
	if doc.Kind == 0 {
		return nil
	}
	root := deref(&doc)
	if root == nil || root.Kind == 0 || root.Tag == "!!null" {
		return nil
	}
	if root.Kind != yaml.MappingNode {
		return []ValidationError{{Field: "config", Reason: "config.yaml must be a mapping"}}
	}

	var errs []ValidationError
	secretFields := map[string]bool{}
	scanSecretKeys(root, "", &errs, secretFields)
	checkAllowedKeys(root, "", topLevelKeys, &errs, secretFields)
	return errs
}

func scanSecretKeys(node *yaml.Node, path string, errs *[]ValidationError, secretFields map[string]bool) {
	node = deref(node)
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			keyNode, valueNode := node.Content[i], node.Content[i+1]
			key := keyNode.Value
			childPath := joinField(path, key)
			if secretKeyNames[strings.ToLower(key)] {
				*errs = append(*errs, ValidationError{
					Field:  childPath,
					Reason: "secret keys are not allowed in config.yaml; use environment variables",
				})
				secretFields[childPath] = true
			}
			scanSecretKeys(valueNode, childPath, errs, secretFields)
		}
	case yaml.SequenceNode:
		for i, item := range node.Content {
			scanSecretKeys(item, fmt.Sprintf("%s[%d]", path, i), errs, secretFields)
		}
	}
}

func checkAllowedKeys(node *yaml.Node, path string, allowed map[string]bool, errs *[]ValidationError, secretFields map[string]bool) {
	node = deref(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode, valueNode := node.Content[i], node.Content[i+1]
		key := keyNode.Value
		childPath := joinField(path, key)
		if secretFields[childPath] {
			continue
		}
		if !allowed[key] {
			*errs = append(*errs, ValidationError{
				Field:  childPath,
				Reason: "unknown field: " + childPath,
			})
			continue
		}
		if path == "" && key == "subscriptions" {
			valueNode = deref(valueNode)
			if valueNode != nil && valueNode.Kind == yaml.SequenceNode {
				for i, item := range valueNode.Content {
					itemPath := fmt.Sprintf("subscriptions[%d]", i)
					checkAllowedKeys(item, itemPath, subscriptionKeys, errs, secretFields)
				}
			}
			continue
		}
		if nested, ok := nestedKeys[key]; ok && path == "" {
			checkAllowedKeys(valueNode, childPath, nested, errs, secretFields)
		}
	}
}

func deref(node *yaml.Node) *yaml.Node {
	for node != nil {
		switch node.Kind {
		case yaml.AliasNode:
			node = node.Alias
		case yaml.DocumentNode:
			if len(node.Content) == 0 {
				return nil
			}
			node = node.Content[0]
		default:
			return node
		}
	}
	return nil
}

func joinField(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func envValue(lookupEnv func(string) (string, bool), key string) string {
	value, ok := lookupEnv(key)
	if !ok {
		return ""
	}
	return value
}
