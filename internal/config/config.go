package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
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
	ActressActorID string
	Note           string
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
	idPattern       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	categoryPattern = regexp.MustCompile(`^[A-Za-z0-9 _-]{1,32}$`)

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
		QBT:   QBTConfig{Category: "jav"},
		MTeam: MTeamConfig{Enabled: true},
		Loop:  LoopConfig{Poll: 15 * time.Minute, Subscription: 15 * time.Minute, MaxPerRound: 10},
		HTTP:  HTTPConfig{MetricsListen: ":9108"},
		Log:   LogConfig{Level: "info", Format: "json"},
	}
	var errs []ValidationError

	data, err := os.ReadFile(path)
	if err != nil {
		errs = append(errs, ValidationError{Field: "config", Reason: fmt.Sprintf("cannot read config file: %v", err)})
	} else {
		errs = append(errs, parseYAML(data, &cfg)...)
	}
	errs = validateConfig(&cfg, errs)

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

func parseYAML(data []byte, cfg *Config) []ValidationError {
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
	errs = append(errs, parseConfig(root, cfg)...)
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

func parseConfig(root *yaml.Node, cfg *Config) []ValidationError {
	var errs []ValidationError
	root = deref(root)

	if section, ok := mappingValue(root, "javdb"); ok && !isNullNode(section) {
		if section.Kind != yaml.MappingNode {
			errs = append(errs, typeError("javdb", "must be a mapping"))
		} else {
			if v, ok := mappingValue(section, "list_id"); ok && !isNullNode(v) {
				if s, ok := parseString(v, "javdb.list_id", &errs); ok {
					cfg.JavDB.ListID = s
				}
			}
		}
	}

	if subs, ok := mappingValue(root, "subscriptions"); ok && !isNullNode(subs) {
		if subs.Kind != yaml.SequenceNode {
			errs = append(errs, typeError("subscriptions", "must be a list"))
		} else {
			for i, item := range subs.Content {
				item = deref(item)
				itemField := fmt.Sprintf("subscriptions[%d]", i)
				if item == nil || item.Kind != yaml.MappingNode {
					errs = append(errs, typeError(itemField, "must be a mapping"))
					cfg.Subscriptions = append(cfg.Subscriptions, Subscription{})
					continue
				}
				var sub Subscription
				if v, ok := mappingValue(item, "id"); ok && !isNullNode(v) {
					if s, ok := parseString(v, itemField+".id", &errs); ok {
						sub.ActressActorID = s
					}
				}
				if v, ok := mappingValue(item, "note"); ok && !isNullNode(v) {
					if s, ok := parseString(v, itemField+".note", &errs); ok {
						sub.Note = s
					}
				}
				cfg.Subscriptions = append(cfg.Subscriptions, sub)
			}
		}
	}

	if section, ok := mappingValue(root, "qbt"); ok && !isNullNode(section) {
		if section.Kind != yaml.MappingNode {
			errs = append(errs, typeError("qbt", "must be a mapping"))
		} else {
			if v, ok := mappingValue(section, "url"); ok && !isNullNode(v) {
				if s, ok := parseString(v, "qbt.url", &errs); ok {
					cfg.QBT.URL = s
				}
			}
			if v, ok := mappingValue(section, "username"); ok && !isNullNode(v) {
				if s, ok := parseString(v, "qbt.username", &errs); ok {
					cfg.QBT.Username = s
				}
			}
			if v, ok := mappingValue(section, "category"); ok && !isNullNode(v) {
				if s, ok := parseString(v, "qbt.category", &errs); ok {
					cfg.QBT.Category = s
				}
			}
		}
	}

	if section, ok := mappingValue(root, "mteam"); ok && !isNullNode(section) {
		if section.Kind != yaml.MappingNode {
			errs = append(errs, typeError("mteam", "must be a mapping"))
		} else if v, ok := mappingValue(section, "enabled"); ok && !isNullNode(v) {
			if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" {
				errs = append(errs, typeError("mteam.enabled", "must be a boolean"))
			} else if b, err := strconv.ParseBool(v.Value); err != nil {
				errs = append(errs, typeError("mteam.enabled", "must be a boolean"))
			} else {
				cfg.MTeam.Enabled = b
			}
		}
	}

	if section, ok := mappingValue(root, "loop"); ok && !isNullNode(section) {
		if section.Kind != yaml.MappingNode {
			errs = append(errs, typeError("loop", "must be a mapping"))
		} else {
			for _, item := range []struct {
				key string
				dst *time.Duration
			}{
				{"poll", &cfg.Loop.Poll},
				{"subscription", &cfg.Loop.Subscription},
			} {
				field := "loop." + item.key
				if v, ok := mappingValue(section, item.key); ok && !isNullNode(v) {
					d, ok := parseDuration(v, field, &errs)
					if ok {
						*item.dst = d
					}
				}
			}
			if v, ok := mappingValue(section, "max_per_round"); ok && !isNullNode(v) {
				if v.Kind != yaml.ScalarNode {
					errs = append(errs, typeError("loop.max_per_round", "must be an integer"))
				} else if n, err := strconv.Atoi(v.Value); err != nil {
					errs = append(errs, typeError("loop.max_per_round", "must be an integer"))
				} else {
					cfg.Loop.MaxPerRound = n
				}
			}
		}
	}

	if section, ok := mappingValue(root, "http"); ok && !isNullNode(section) {
		if section.Kind != yaml.MappingNode {
			errs = append(errs, typeError("http", "must be a mapping"))
		} else if v, ok := mappingValue(section, "metrics_listen"); ok && !isNullNode(v) {
			if s, ok := parseString(v, "http.metrics_listen", &errs); ok {
				cfg.HTTP.MetricsListen = s
			}
		}
	}

	if section, ok := mappingValue(root, "log"); ok && !isNullNode(section) {
		if section.Kind != yaml.MappingNode {
			errs = append(errs, typeError("log", "must be a mapping"))
		} else {
			if v, ok := mappingValue(section, "level"); ok && !isNullNode(v) {
				if s, ok := parseString(v, "log.level", &errs); ok {
					cfg.Log.Level = s
				}
			}
			if v, ok := mappingValue(section, "format"); ok && !isNullNode(v) {
				if s, ok := parseString(v, "log.format", &errs); ok {
					cfg.Log.Format = s
				}
			}
		}
	}

	return errs
}

func validateConfig(cfg *Config, errs []ValidationError) []ValidationError {
	add := func(field, reason string) {
		if !hasFieldError(errs, field) {
			errs = append(errs, ValidationError{Field: field, Reason: reason})
		}
	}

	switch {
	case cfg.JavDB.ListID == "":
		add("javdb.list_id", "is required")
	case !idPattern.MatchString(cfg.JavDB.ListID):
		add("javdb.list_id", "must match ^[A-Za-z0-9_-]{1,32}$")
	}

	seenIDs := map[string]int{}
	for i, sub := range cfg.Subscriptions {
		field := fmt.Sprintf("subscriptions[%d].id", i)
		if sub.ActressActorID == "" {
			add(field, "is required")
			continue
		}
		if !idPattern.MatchString(sub.ActressActorID) {
			add(field, "must match ^[A-Za-z0-9_-]{1,32}$")
			continue
		}
		if first, ok := seenIDs[sub.ActressActorID]; ok {
			add(field, fmt.Sprintf("duplicate subscription id (first at subscriptions[%d].id)", first))
		} else {
			seenIDs[sub.ActressActorID] = i
		}
	}

	if cfg.QBT.URL == "" {
		add("qbt.url", "is required")
	} else if reason := validateQBTURL(cfg.QBT.URL); reason != "" {
		add("qbt.url", reason)
	}

	switch {
	case cfg.QBT.Category == "":
		add("qbt.category", "must not be empty")
	case !categoryPattern.MatchString(cfg.QBT.Category):
		add("qbt.category", "must match ^[A-Za-z0-9 _-]{1,32}$")
	}

	for _, item := range []struct {
		field string
		value time.Duration
	}{
		{"loop.poll", cfg.Loop.Poll},
		{"loop.subscription", cfg.Loop.Subscription},
	} {
		if item.value != 0 && (item.value < time.Minute || item.value > 24*time.Hour) {
			add(item.field, "must be 0 or between 1m and 24h")
		}
	}

	if cfg.Loop.MaxPerRound < 1 || cfg.Loop.MaxPerRound > 500 {
		add("loop.max_per_round", "must be between 1 and 500")
	}

	if cfg.HTTP.MetricsListen == "" {
		add("http.metrics_listen", "must not be empty")
	}

	switch cfg.Log.Level {
	case "info", "debug", "warn", "error":
	default:
		add("log.level", "must be one of info, debug, warn, error")
	}

	switch cfg.Log.Format {
	case "json", "text":
	default:
		add("log.format", "must be one of json, text")
	}

	return errs
}

func hasFieldError(errs []ValidationError, field string) bool {
	for _, err := range errs {
		if err.Field == field {
			return true
		}
	}
	return false
}

func validateQBTURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "must be http(s)://host[:port] without path or query"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "scheme must be http or https"
	}
	if u.Host == "" || u.Hostname() == "" {
		return "host is required"
	}
	if u.User != nil {
		return "must not include user info"
	}
	if u.Path != "" || u.RawPath != "" {
		return "must not include a path"
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "must not include a query"
	}
	if u.Fragment != "" {
		return "must not include a fragment"
	}
	return ""
}

func parseString(node *yaml.Node, field string, errs *[]ValidationError) (string, bool) {
	node = deref(node)
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		*errs = append(*errs, typeError(field, "must be a string"))
		return "", false
	}
	return node.Value, true
}

func parseDuration(node *yaml.Node, field string, errs *[]ValidationError) (time.Duration, bool) {
	node = deref(node)
	if node == nil || node.Kind != yaml.ScalarNode {
		*errs = append(*errs, typeError(field, "must be a duration such as 15m"))
		return 0, false
	}
	d, err := time.ParseDuration(node.Value)
	if err != nil {
		*errs = append(*errs, typeError(field, "must be a duration such as 15m"))
		return 0, false
	}
	return d, true
}

func mappingValue(node *yaml.Node, key string) (*yaml.Node, bool) {
	node = deref(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, false
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return deref(node.Content[i+1]), true
		}
	}
	return nil, false
}

func isNullNode(node *yaml.Node) bool {
	node = deref(node)
	return node == nil || node.Tag == "!!null"
}

func typeError(field, reason string) ValidationError {
	return ValidationError{Field: field, Reason: reason}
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
