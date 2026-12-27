// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package alerting

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/url"
	"time"

	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"gopkg.in/yaml.v2"
)

// MarshalSecretValue controls whether Secret/SecretURL/SecretTemplateURL emit
// their real value during JSON/YAML marshaling (true when persisting to DB).
var MarshalSecretValue = false

const secretToken = "<secret>"

// Secret is a string whose serialized form is redacted unless MarshalSecretValue is true.
type Secret string

func (s Secret) MarshalYAML() (any, error) {
	if s == "" {
		return "", nil
	}
	if MarshalSecretValue {
		return string(s), nil
	}
	return secretToken, nil
}

func (s Secret) MarshalJSON() ([]byte, error) {
	if s == "" {
		return json.Marshal("")
	}
	if MarshalSecretValue {
		return json.Marshal(string(s))
	}
	return json.Marshal(secretToken)
}

func (s *Secret) UnmarshalYAML(unmarshal func(any) error) error {
	var plain string
	if err := unmarshal(&plain); err != nil {
		return err
	}
	*s = Secret(plain)
	return nil
}

func (s *Secret) UnmarshalJSON(data []byte) error {
	var plain string
	if err := json.Unmarshal(data, &plain); err != nil {
		return err
	}
	*s = Secret(plain)
	return nil
}

// SecretTemplateURL is a URL template string that redacts unless MarshalSecretValue is true.
type SecretTemplateURL string

func (s SecretTemplateURL) MarshalYAML() (any, error) {
	if s == "" {
		return "", nil
	}
	if MarshalSecretValue {
		return string(s), nil
	}
	return secretToken, nil
}

func (s SecretTemplateURL) MarshalJSON() ([]byte, error) {
	if s == "" {
		return json.Marshal("")
	}
	if MarshalSecretValue {
		return json.Marshal(string(s))
	}
	return json.Marshal(secretToken)
}

// URL wraps *url.URL with JSON/YAML string marshaling and safe Copy.
type URL struct {
	*url.URL
}

func MustParseURL(raw string) *URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return &URL{URL: u}
}

func (u *URL) Copy() *URL {
	if u == nil || u.URL == nil {
		return nil
	}
	cp := *u.URL
	return &URL{URL: &cp}
}

func (u *URL) String() string {
	if u == nil || u.URL == nil {
		return ""
	}
	return u.URL.String()
}

func (u *URL) MarshalYAML() (any, error) {
	if u == nil || u.URL == nil {
		return nil, nil
	}
	return u.URL.String(), nil
}

func (u *URL) UnmarshalYAML(unmarshal func(any) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	if s == "" {
		u.URL = nil
		return nil
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return err
	}
	u.URL = parsed
	return nil
}

func (u *URL) MarshalJSON() ([]byte, error) {
	if u == nil || u.URL == nil {
		return json.Marshal(nil)
	}
	return json.Marshal(u.URL.String())
}

func (u *URL) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s == "" {
		u.URL = nil
		return nil
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return err
	}
	u.URL = parsed
	return nil
}

// SecretURL wraps *url.URL and redacts on marshal unless MarshalSecretValue is true.
type SecretURL struct {
	*url.URL
}

func (u *SecretURL) Copy() *URL {
	if u == nil || u.URL == nil {
		return nil
	}
	cp := *u.URL
	return &URL{URL: &cp}
}

func (u *SecretURL) String() string {
	if u == nil || u.URL == nil {
		return ""
	}
	return u.URL.String()
}

func (u *SecretURL) MarshalYAML() (any, error) {
	if u == nil || u.URL == nil {
		return nil, nil
	}
	if MarshalSecretValue {
		return u.URL.String(), nil
	}
	return secretToken, nil
}

func (u *SecretURL) UnmarshalYAML(unmarshal func(any) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	if s == "" {
		u.URL = nil
		return nil
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return err
	}
	u.URL = parsed
	return nil
}

func (u *SecretURL) MarshalJSON() ([]byte, error) {
	if u == nil || u.URL == nil {
		return json.Marshal(nil)
	}
	if MarshalSecretValue {
		return json.Marshal(u.URL.String())
	}
	return json.Marshal(secretToken)
}

func (u *SecretURL) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s == "" {
		u.URL = nil
		return nil
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return err
	}
	u.URL = parsed
	return nil
}

// HostPort represents a host:port pair serialized as a single string.
type HostPort struct {
	Host string
	Port string
}

func (hp HostPort) String() string {
	if hp.Host == "" && hp.Port == "" {
		return ""
	}
	if hp.Port == "" {
		return hp.Host
	}
	return net.JoinHostPort(hp.Host, hp.Port)
}

func (hp HostPort) MarshalYAML() (any, error) {
	return hp.String(), nil
}

func (hp *HostPort) UnmarshalYAML(unmarshal func(any) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	return hp.parse(s)
}

func (hp HostPort) MarshalJSON() ([]byte, error) {
	return json.Marshal(hp.String())
}

func (hp *HostPort) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	return hp.parse(s)
}

func (hp *HostPort) parse(s string) error {
	if s == "" {
		hp.Host = ""
		hp.Port = ""
		return nil
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return fmt.Errorf("invalid host:port %q: %w", s, err)
	}
	hp.Host = host
	hp.Port = port
	return nil
}

// NotifierConfig holds common options embedded in all receiver configs.
type NotifierConfig struct {
	VSendResolved bool `yaml:"send_resolved" json:"send_resolved"`
}

func (nc *NotifierConfig) SendResolved() bool {
	return nc.VSendResolved
}

// GlobalConfig defines global default settings inherited by receivers.
type GlobalConfig struct {
	ResolveTimeout model.Duration `yaml:"resolve_timeout,omitempty" json:"resolve_timeout,omitempty" mapstructure:"resolve_timeout"`

	HTTPConfig *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty" mapstructure:"http_config"`

	SMTPFrom             string   `yaml:"smtp_from,omitempty" json:"smtp_from,omitempty" mapstructure:"smtp_from"`
	SMTPHello            string   `yaml:"smtp_hello,omitempty" json:"smtp_hello,omitempty" mapstructure:"smtp_hello"`
	SMTPSmarthost        HostPort `yaml:"smtp_smarthost,omitempty" json:"smtp_smarthost,omitempty" mapstructure:"smtp_smarthost"`
	SMTPAuthUsername     string   `yaml:"smtp_auth_username,omitempty" json:"smtp_auth_username,omitempty" mapstructure:"smtp_auth_username"`
	SMTPAuthPassword     Secret   `yaml:"smtp_auth_password,omitempty" json:"smtp_auth_password,omitempty" mapstructure:"smtp_auth_password"`
	SMTPAuthPasswordFile string   `yaml:"smtp_auth_password_file,omitempty" json:"smtp_auth_password_file,omitempty" mapstructure:"smtp_auth_password_file"`
	SMTPAuthSecret       Secret   `yaml:"smtp_auth_secret,omitempty" json:"smtp_auth_secret,omitempty" mapstructure:"smtp_auth_secret"`
	SMTPAuthSecretFile   string   `yaml:"smtp_auth_secret_file,omitempty" json:"smtp_auth_secret_file,omitempty" mapstructure:"smtp_auth_secret_file"`
	SMTPAuthIdentity     string   `yaml:"smtp_auth_identity,omitempty" json:"smtp_auth_identity,omitempty" mapstructure:"smtp_auth_identity"`
	SMTPRequireTLS       bool     `yaml:"smtp_require_tls" json:"smtp_require_tls" mapstructure:"smtp_require_tls"`

	SlackAPIURL      *SecretURL `yaml:"slack_api_url,omitempty" json:"slack_api_url,omitempty" mapstructure:"slack_api_url"`
	SlackAPIURLFile  string     `yaml:"slack_api_url_file,omitempty" json:"slack_api_url_file,omitempty" mapstructure:"slack_api_url_file"`
	SlackAppToken    Secret     `yaml:"slack_app_token,omitempty" json:"slack_app_token,omitempty" mapstructure:"slack_app_token"`
	SlackAppURL      *URL       `yaml:"slack_app_url,omitempty" json:"slack_app_url,omitempty" mapstructure:"slack_app_url"`
	PagerdutyURL     *URL       `yaml:"pagerduty_url,omitempty" json:"pagerduty_url,omitempty" mapstructure:"pagerduty_url"`
	OpsGenieAPIURL   *URL       `yaml:"opsgenie_api_url,omitempty" json:"opsgenie_api_url,omitempty" mapstructure:"opsgenie_api_url"`
	OpsGenieAPIKey   Secret     `yaml:"opsgenie_api_key,omitempty" json:"opsgenie_api_key,omitempty" mapstructure:"opsgenie_api_key"`
	VictorOpsAPIURL  *URL       `yaml:"victorops_api_url,omitempty" json:"victorops_api_url,omitempty" mapstructure:"victorops_api_url"`
	VictorOpsAPIKey  Secret     `yaml:"victorops_api_key,omitempty" json:"victorops_api_key,omitempty" mapstructure:"victorops_api_key"`
	WeChatAPIURL     *URL       `yaml:"wechat_api_url,omitempty" json:"wechat_api_url,omitempty" mapstructure:"wechat_api_url"`
	WeChatAPISecret  Secret     `yaml:"wechat_api_secret,omitempty" json:"wechat_api_secret,omitempty" mapstructure:"wechat_api_secret"`
	WeChatAPICorpID  string     `yaml:"wechat_api_corp_id,omitempty" json:"wechat_api_corp_id,omitempty" mapstructure:"wechat_api_corp_id"`
	TelegramAPIURL   *URL       `yaml:"telegram_api_url,omitempty" json:"telegram_api_url,omitempty" mapstructure:"telegram_api_url"`
	WebexAPIURL      *URL       `yaml:"webex_api_url,omitempty" json:"webex_api_url,omitempty" mapstructure:"webex_api_url"`
	RocketchatAPIURL *URL       `yaml:"rocketchat_api_url,omitempty" json:"rocketchat_api_url,omitempty" mapstructure:"rocketchat_api_url"`
}

// DefaultGlobalConfig returns standard Alertmanager global defaults.
func DefaultGlobalConfig() GlobalConfig {
	httpCfg := commoncfg.DefaultHTTPClientConfig
	return GlobalConfig{
		ResolveTimeout:  model.Duration(5 * time.Minute),
		HTTPConfig:      &httpCfg,
		SMTPHello:       "localhost",
		SMTPRequireTLS:  true,
		SlackAppURL:     MustParseURL("https://slack.com/api/chat.postMessage"),
		PagerdutyURL:    MustParseURL("https://events.pagerduty.com/v2/enqueue"),
		OpsGenieAPIURL:  MustParseURL("https://api.opsgenie.com/"),
		VictorOpsAPIURL: MustParseURL("https://alert.victorops.com/integrations/generic/20131114/alert/"),
		WeChatAPIURL:    MustParseURL("https://qyapi.weixin.qq.com/cgi-bin/"),
		TelegramAPIURL:  MustParseURL("https://api.telegram.org"),
		WebexAPIURL:     MustParseURL("https://webexapis.com/v1/messages"),
	}
}

// TimeIntervalEntry pairs a name with one or more recurring TimeInterval definitions.
type TimeIntervalEntry struct {
	Name          string         `yaml:"name" json:"name"`
	TimeIntervals []TimeInterval `yaml:"time_intervals" json:"time_intervals"`
}

// InhibitRule suppresses target alerts while matching source alerts are active.
type InhibitRule struct {
	SourceMatchers Matchers `yaml:"source_matchers,omitempty" json:"source_matchers,omitempty"`
	TargetMatchers Matchers `yaml:"target_matchers,omitempty" json:"target_matchers,omitempty"`
	Equal          []string `yaml:"equal,omitempty" json:"equal,omitempty"`
}

// Route defines a routing tree node in YAML/JSON configuration.
type Route struct {
	Receiver            string            `yaml:"receiver,omitempty" json:"receiver,omitempty"`
	GroupByStr          []string          `yaml:"group_by,omitempty" json:"group_by,omitempty"`
	GroupBy             []model.LabelName `yaml:"-" json:"-"`
	GroupByAll          bool              `yaml:"-" json:"-"`
	Matchers            Matchers          `yaml:"matchers,omitempty" json:"matchers,omitempty"`
	Routes              []*Route          `yaml:"routes,omitempty" json:"routes,omitempty"`
	Continue            bool              `yaml:"continue,omitempty" json:"continue,omitempty"`
	GroupWait           *model.Duration   `yaml:"group_wait,omitempty" json:"group_wait,omitempty"`
	GroupInterval       *model.Duration   `yaml:"group_interval,omitempty" json:"group_interval,omitempty"`
	RepeatInterval      *model.Duration   `yaml:"repeat_interval,omitempty" json:"repeat_interval,omitempty"`
	MuteTimeIntervals   []string          `yaml:"mute_time_intervals,omitempty" json:"mute_time_intervals,omitempty"`
	ActiveTimeIntervals []string          `yaml:"active_time_intervals,omitempty" json:"active_time_intervals,omitempty"`
}

func (r *Route) UnmarshalYAML(unmarshal func(any) error) error {
	type plain Route
	if err := unmarshal((*plain)(r)); err != nil {
		return err
	}
	seen := make(map[model.LabelName]struct{}, len(r.GroupByStr))
	for _, s := range r.GroupByStr {
		if s == "..." {
			if len(r.GroupByStr) > 1 {
				return fmt.Errorf("cannot use special label '...' with other labels in group_by")
			}
			r.GroupByAll = true
			continue
		}
		ln := model.LabelName(s)
		if _, dup := seen[ln]; dup {
			return fmt.Errorf("duplicated label %q in group_by", s)
		}
		seen[ln] = struct{}{}
		r.GroupBy = append(r.GroupBy, ln)
	}
	return nil
}

// Config is the top-level alertmanager configuration.
type Config struct {
	Global            *GlobalConfig       `yaml:"global,omitempty" json:"global,omitempty"`
	Route             *Route              `yaml:"route,omitempty" json:"route,omitempty"`
	InhibitRules      []InhibitRule       `yaml:"inhibit_rules,omitempty" json:"inhibit_rules,omitempty"`
	Receivers         []Receiver          `yaml:"receivers,omitempty" json:"receivers,omitempty"`
	Templates         []string            `yaml:"templates,omitempty" json:"templates,omitempty"`
	MuteTimeIntervals []TimeIntervalEntry `yaml:"mute_time_intervals,omitempty" json:"mute_time_intervals,omitempty"`
	TimeIntervals     []TimeIntervalEntry `yaml:"time_intervals,omitempty" json:"time_intervals,omitempty"`
}

// Load parses YAML alertmanager configuration and applies global defaults.
func Load(s string) (*Config, error) {
	cfg := &Config{}
	if err := yaml.Unmarshal([]byte(s), cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) UnmarshalYAML(unmarshal func(any) error) error {
	type plain Config
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}
	if c.Global == nil {
		g := DefaultGlobalConfig()
		c.Global = &g
	}
	if c.Global.HTTPConfig == nil {
		hc := commoncfg.DefaultHTTPClientConfig
		c.Global.HTTPConfig = &hc
	}
	if c.Global.SlackAppURL == nil {
		c.Global.SlackAppURL = MustParseURL("https://slack.com/api/chat.postMessage")
	}
	if c.Global.PagerdutyURL == nil {
		c.Global.PagerdutyURL = MustParseURL("https://events.pagerduty.com/v2/enqueue")
	}
	if c.Global.OpsGenieAPIURL == nil {
		c.Global.OpsGenieAPIURL = MustParseURL("https://api.opsgenie.com/")
	}
	if c.Global.TelegramAPIURL == nil {
		c.Global.TelegramAPIURL = MustParseURL("https://api.telegram.org")
	}

	// Inherit global defaults into all configured receivers.
	for i := range c.Receivers {
		c.applyGlobalToReceiver(&c.Receivers[i])
	}
	return nil
}

func (c *Config) applyGlobalToReceiver(r *Receiver) {
	g := c.Global
	if g == nil {
		return
	}
	httpDef := func() *commoncfg.HTTPClientConfig {
		cp := *g.HTTPConfig
		return &cp
	}

	for _, ec := range r.EmailConfigs {
		if ec.Smarthost.Host == "" && ec.Smarthost.Port == "" {
			ec.Smarthost = g.SMTPSmarthost
		}
		if ec.From == "" {
			ec.From = g.SMTPFrom
		}
		if ec.Hello == "" {
			ec.Hello = g.SMTPHello
		}
		if ec.AuthUsername == "" {
			ec.AuthUsername = g.SMTPAuthUsername
		}
		if ec.AuthPassword == "" && ec.AuthPasswordFile == "" {
			ec.AuthPassword = g.SMTPAuthPassword
			ec.AuthPasswordFile = g.SMTPAuthPasswordFile
		}
		if ec.AuthSecret == "" && ec.AuthSecretFile == "" {
			ec.AuthSecret = g.SMTPAuthSecret
			ec.AuthSecretFile = g.SMTPAuthSecretFile
		}
		if ec.AuthIdentity == "" {
			ec.AuthIdentity = g.SMTPAuthIdentity
		}
		if ec.RequireTLS == nil {
			req := g.SMTPRequireTLS
			ec.RequireTLS = &req
		}
	}

	for _, sc := range r.SlackConfigs {
		if sc.HTTPConfig == nil {
			sc.HTTPConfig = httpDef()
		}
		if sc.APIURL == nil && sc.APIURLFile == "" && g.SlackAPIURL != nil {
			sc.APIURL = g.SlackAPIURL
		}
		if sc.AppURL == nil && g.SlackAppURL != nil {
			sc.AppURL = g.SlackAppURL.Copy()
		}
	}

	for _, pc := range r.PagerdutyConfigs {
		if pc.HTTPConfig == nil {
			pc.HTTPConfig = httpDef()
		}
		if pc.URL == nil && g.PagerdutyURL != nil {
			pc.URL = g.PagerdutyURL.Copy()
		}
		if pc.Source == "" {
			pc.Source = pc.Client
		}
		if pc.Details == nil {
			pc.Details = maps.Clone(DefaultPagerdutyDetails)
		}
	}

	for _, oc := range r.OpsGenieConfigs {
		if oc.HTTPConfig == nil {
			oc.HTTPConfig = httpDef()
		}
		if oc.APIURL == nil && g.OpsGenieAPIURL != nil {
			oc.APIURL = g.OpsGenieAPIURL.Copy()
		}
		if oc.APIKey == "" && oc.APIKeyFile == "" {
			oc.APIKey = g.OpsGenieAPIKey
		}
	}

	for _, wc := range r.WebhookConfigs {
		if wc.HTTPConfig == nil {
			wc.HTTPConfig = httpDef()
		}
	}

	for _, mc := range r.MSTeamsConfigs {
		if mc.HTTPConfig == nil {
			mc.HTTPConfig = httpDef()
		}
	}

	for _, mc := range r.MSTeamsV2Configs {
		if mc.HTTPConfig == nil {
			mc.HTTPConfig = httpDef()
		}
	}

	for _, tc := range r.TelegramConfigs {
		if tc.HTTPConfig == nil {
			tc.HTTPConfig = httpDef()
		}
		if tc.APIUrl == nil && g.TelegramAPIURL != nil {
			tc.APIUrl = g.TelegramAPIURL.Copy()
		}
	}

	for _, dc := range r.DiscordConfigs {
		if dc.HTTPConfig == nil {
			dc.HTTPConfig = httpDef()
		}
	}

	for _, zc := range r.ZAPConfigs {
		if zc.HTTPConfig == nil {
			zc.HTTPConfig = httpDef()
		}
	}
}

// Receiver groups notification channel configurations under a single name.
type Receiver struct {
	Name              string              `yaml:"name" json:"name"`
	EmailConfigs      []*EmailConfig      `yaml:"email_configs,omitempty" json:"email_configs,omitempty"`
	PagerdutyConfigs  []*PagerdutyConfig  `yaml:"pagerduty_configs,omitempty" json:"pagerduty_configs,omitempty"`
	SlackConfigs      []*SlackConfig      `yaml:"slack_configs,omitempty" json:"slack_configs,omitempty"`
	WebhookConfigs    []*WebhookConfig    `yaml:"webhook_configs,omitempty" json:"webhook_configs,omitempty"`
	OpsGenieConfigs   []*OpsGenieConfig   `yaml:"opsgenie_configs,omitempty" json:"opsgenie_configs,omitempty"`
	WechatConfigs     []*WechatConfig     `yaml:"wechat_configs,omitempty" json:"wechat_configs,omitempty"`
	PushoverConfigs   []*PushoverConfig   `yaml:"pushover_configs,omitempty" json:"pushover_configs,omitempty"`
	VictorOpsConfigs  []*VictorOpsConfig  `yaml:"victorops_configs,omitempty" json:"victorops_configs,omitempty"`
	SNSConfigs        []*SNSConfig        `yaml:"sns_configs,omitempty" json:"sns_configs,omitempty"`
	TelegramConfigs   []*TelegramConfig   `yaml:"telegram_configs,omitempty" json:"telegram_configs,omitempty"`
	DiscordConfigs    []*DiscordConfig    `yaml:"discord_configs,omitempty" json:"discord_configs,omitempty"`
	WebexConfigs      []*WebexConfig      `yaml:"webex_configs,omitempty" json:"webex_configs,omitempty"`
	MSTeamsConfigs    []*MSTeamsConfig    `yaml:"msteams_configs,omitempty" json:"msteams_configs,omitempty"`
	MSTeamsV2Configs  []*MSTeamsV2Config  `yaml:"msteamsv2_configs,omitempty" json:"msteamsv2_configs,omitempty"`
	JiraConfigs       []*JiraConfig       `yaml:"jira_configs,omitempty" json:"jira_configs,omitempty"`
	RocketchatConfigs []*RocketchatConfig `yaml:"rocketchat_configs,omitempty" json:"rocketchat_configs,omitempty"`
	MattermostConfigs []*MattermostConfig `yaml:"mattermost_configs,omitempty" json:"mattermost_configs,omitempty"`
	ZAPConfigs        []*ZAPConfig        `yaml:"zap_configs,omitempty" json:"zap_configs,omitempty"`
}

func (r *Receiver) UnmarshalYAML(unmarshal func(any) error) error {
	type plain Receiver
	if err := unmarshal((*plain)(r)); err != nil {
		return err
	}
	if r.Name == "" {
		return fmt.Errorf("missing name for receiver")
	}
	return nil
}

// --- Email ---

const DefaultEmailSubject = `{{ template "email.default.subject" . }}`

type ThreadingConfig struct {
	Enabled      bool   `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	ThreadByDate string `yaml:"thread_by_date,omitempty" json:"thread_by_date,omitempty"`
}

type EmailConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`

	To               string              `yaml:"to,omitempty" json:"to,omitempty"`
	From             string              `yaml:"from,omitempty" json:"from,omitempty"`
	Hello            string              `yaml:"hello,omitempty" json:"hello,omitempty"`
	Smarthost        HostPort            `yaml:"smarthost,omitempty" json:"smarthost,omitempty"`
	AuthUsername     string              `yaml:"auth_username,omitempty" json:"auth_username,omitempty"`
	AuthPassword     Secret              `yaml:"auth_password,omitempty" json:"auth_password,omitempty"`
	AuthPasswordFile string              `yaml:"auth_password_file,omitempty" json:"auth_password_file,omitempty"`
	AuthSecret       Secret              `yaml:"auth_secret,omitempty" json:"auth_secret,omitempty"`
	AuthSecretFile   string              `yaml:"auth_secret_file,omitempty" json:"auth_secret_file,omitempty"`
	AuthIdentity     string              `yaml:"auth_identity,omitempty" json:"auth_identity,omitempty"`
	Headers          map[string]string   `yaml:"headers,omitempty" json:"headers,omitempty"`
	HTML             string              `yaml:"html,omitempty" json:"html,omitempty"`
	Text             string              `yaml:"text,omitempty" json:"text,omitempty"`
	RequireTLS       *bool               `yaml:"require_tls,omitempty" json:"require_tls,omitempty"`
	ForceImplicitTLS *bool               `yaml:"force_implicit_tls,omitempty" json:"force_implicit_tls,omitempty"`
	TLSConfig        *commoncfg.TLSConfig `yaml:"tls_config,omitempty" json:"tls_config,omitempty"`
	Threading        ThreadingConfig      `yaml:"threading,omitempty" json:"threading,omitempty"`
}

var DefaultEmailConfig = EmailConfig{
	NotifierConfig: NotifierConfig{VSendResolved: false},
	HTML:           `{{ template "email.default.html" . }}`,
	Text:           ``,
}

func (c *EmailConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultEmailConfig
	type plain EmailConfig
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}
	if c.TLSConfig == nil {
		c.TLSConfig = &commoncfg.TLSConfig{}
	}
	return nil
}

// --- Slack ---

type SlackField struct {
	Title string `yaml:"title,omitempty" json:"title,omitempty"`
	Value string `yaml:"value,omitempty" json:"value,omitempty"`
	Short *bool  `yaml:"short,omitempty" json:"short,omitempty"`
}

type SlackConfirmationField struct {
	Text        string `yaml:"text,omitempty" json:"text,omitempty"`
	Title       string `yaml:"title,omitempty" json:"title,omitempty"`
	OkText      string `yaml:"ok_text,omitempty" json:"ok_text,omitempty"`
	DismissText string `yaml:"dismiss_text,omitempty" json:"dismiss_text,omitempty"`
}

type SlackAction struct {
	Type         string                  `yaml:"type,omitempty" json:"type,omitempty"`
	Text         string                  `yaml:"text,omitempty" json:"text,omitempty"`
	URL          string                  `yaml:"url,omitempty" json:"url,omitempty"`
	Style        string                  `yaml:"style,omitempty" json:"style,omitempty"`
	Name         string                  `yaml:"name,omitempty" json:"name,omitempty"`
	Value        string                  `yaml:"value,omitempty" json:"value,omitempty"`
	ConfirmField *SlackConfirmationField `yaml:"confirm,omitempty" json:"confirm,omitempty"`
}

type SlackConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig   *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APIURL       *SecretURL                  `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	APIURLFile   string                      `yaml:"api_url_file,omitempty" json:"api_url_file,omitempty"`
	AppToken     Secret                      `yaml:"app_token,omitempty" json:"app_token,omitempty"`
	AppTokenFile string                      `yaml:"app_token_file,omitempty" json:"app_token_file,omitempty"`
	AppURL       *URL                        `yaml:"app_url,omitempty" json:"app_url,omitempty"`
	Channel      string                      `yaml:"channel,omitempty" json:"channel,omitempty"`
	Username     string                      `yaml:"username,omitempty" json:"username,omitempty"`
	Color        string                      `yaml:"color,omitempty" json:"color,omitempty"`
	Title        string                      `yaml:"title,omitempty" json:"title,omitempty"`
	TitleLink    string                      `yaml:"title_link,omitempty" json:"title_link,omitempty"`
	Pretext      string                      `yaml:"pretext,omitempty" json:"pretext,omitempty"`
	Text         string                      `yaml:"text,omitempty" json:"text,omitempty"`
	MessageText  string                      `yaml:"message_text,omitempty" json:"message_text,omitempty"`
	Fields       []*SlackField               `yaml:"fields,omitempty" json:"fields,omitempty"`
	ShortFields  bool                        `yaml:"short_fields,omitempty" json:"short_fields,omitempty"`
	Footer       string                      `yaml:"footer,omitempty" json:"footer,omitempty"`
	Fallback     string                      `yaml:"fallback,omitempty" json:"fallback,omitempty"`
	CallbackID   string                      `yaml:"callback_id,omitempty" json:"callback_id,omitempty"`
	IconEmoji    string                      `yaml:"icon_emoji,omitempty" json:"icon_emoji,omitempty"`
	IconURL      string                      `yaml:"icon_url,omitempty" json:"icon_url,omitempty"`
	ImageURL     string                      `yaml:"image_url,omitempty" json:"image_url,omitempty"`
	ThumbURL     string                      `yaml:"thumb_url,omitempty" json:"thumb_url,omitempty"`
	LinkNames    bool                        `yaml:"link_names,omitempty" json:"link_names,omitempty"`
	MrkdwnIn     []string                    `yaml:"mrkdwn_in,omitempty" json:"mrkdwn_in,omitempty"`
	Actions      []*SlackAction              `yaml:"actions,omitempty" json:"actions,omitempty"`
	Timeout      time.Duration               `yaml:"timeout,omitempty" json:"timeout"`
}

var DefaultSlackConfig = SlackConfig{
	NotifierConfig: NotifierConfig{VSendResolved: false},
	Color:          `{{ if eq .Status "firing" }}danger{{ else }}good{{ end }}`,
	Username:       `{{ template "slack.default.username" . }}`,
	Title:          `{{ template "slack.default.title" . }}`,
	TitleLink:      `{{ template "slack.default.titlelink" . }}`,
	IconEmoji:      `{{ template "slack.default.iconemoji" . }}`,
	IconURL:        `{{ template "slack.default.iconurl" . }}`,
	Pretext:        `{{ template "slack.default.pretext" . }}`,
	Text:           `{{ template "slack.default.text" . }}`,
	Fallback:       `{{ template "slack.default.fallback" . }}`,
	CallbackID:     `{{ template "slack.default.callbackid" . }}`,
	Footer:         `{{ template "slack.default.footer" . }}`,
}

func (c *SlackConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultSlackConfig
	type plain SlackConfig
	return unmarshal((*plain)(c))
}

// --- PagerDuty ---

type PagerdutyLink struct {
	Href string `yaml:"href,omitempty" json:"href,omitempty"`
	Text string `yaml:"text,omitempty" json:"text,omitempty"`
}

type PagerdutyImage struct {
	Src  string `yaml:"src,omitempty" json:"src,omitempty"`
	Alt  string `yaml:"alt,omitempty" json:"alt,omitempty"`
	Href string `yaml:"href,omitempty" json:"href,omitempty"`
}

var DefaultPagerdutyDetails = map[string]any{
	"firing":       `{{ .Alerts.Firing | toJson }}`,
	"resolved":     `{{ .Alerts.Resolved | toJson }}`,
	"num_firing":   `{{ .Alerts.Firing | len }}`,
	"num_resolved": `{{ .Alerts.Resolved | len }}`,
}

type PagerdutyConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	ServiceKey     Secret                      `yaml:"service_key,omitempty" json:"service_key,omitempty"`
	ServiceKeyFile string                      `yaml:"service_key_file,omitempty" json:"service_key_file,omitempty"`
	RoutingKey     Secret                      `yaml:"routing_key,omitempty" json:"routing_key,omitempty"`
	RoutingKeyFile string                      `yaml:"routing_key_file,omitempty" json:"routing_key_file,omitempty"`
	URL            *URL                        `yaml:"url,omitempty" json:"url,omitempty"`
	Client         string                      `yaml:"client,omitempty" json:"client,omitempty"`
	ClientURL      string                      `yaml:"client_url,omitempty" json:"client_url,omitempty"`
	Description    string                      `yaml:"description,omitempty" json:"description,omitempty"`
	Details        map[string]any              `yaml:"details,omitempty" json:"details,omitempty"`
	Images         []PagerdutyImage            `yaml:"images,omitempty" json:"images,omitempty"`
	Links          []PagerdutyLink             `yaml:"links,omitempty" json:"links,omitempty"`
	Severity       string                      `yaml:"severity,omitempty" json:"severity,omitempty"`
	Class          string                      `yaml:"class,omitempty" json:"class,omitempty"`
	Component      string                      `yaml:"component,omitempty" json:"component,omitempty"`
	Group          string                      `yaml:"group,omitempty" json:"group,omitempty"`
	Source         string                      `yaml:"source,omitempty" json:"source,omitempty"`
	Timeout        time.Duration               `yaml:"timeout,omitempty" json:"timeout"`
}

var DefaultPagerdutyConfig = PagerdutyConfig{
	NotifierConfig: NotifierConfig{VSendResolved: true},
	Description:    `{{ template "pagerduty.default.description" .}}`,
	Client:         `{{ template "pagerduty.default.client" . }}`,
	ClientURL:      `{{ template "pagerduty.default.clientURL" . }}`,
}

func (c *PagerdutyConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultPagerdutyConfig
	type plain PagerdutyConfig
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}
	if c.Details == nil {
		c.Details = maps.Clone(DefaultPagerdutyDetails)
	}
	return nil
}

// --- OpsGenie ---

type OpsGenieConfigResponder struct {
	ID       string `yaml:"id,omitempty" json:"id,omitempty"`
	Name     string `yaml:"name,omitempty" json:"name,omitempty"`
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	Type     string `yaml:"type,omitempty" json:"type,omitempty"`
}

type OpsGenieConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig   *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APIKey       Secret                      `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	APIKeyFile   string                      `yaml:"api_key_file,omitempty" json:"api_key_file,omitempty"`
	APIURL       *URL                        `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	Message      string                      `yaml:"message,omitempty" json:"message,omitempty"`
	Description  string                      `yaml:"description,omitempty" json:"description,omitempty"`
	Source       string                      `yaml:"source,omitempty" json:"source,omitempty"`
	Details      map[string]string           `yaml:"details,omitempty" json:"details,omitempty"`
	Responders   []OpsGenieConfigResponder   `yaml:"responders,omitempty" json:"responders,omitempty"`
	Tags         string                      `yaml:"tags,omitempty" json:"tags,omitempty"`
	Note         string                      `yaml:"note,omitempty" json:"note,omitempty"`
	Priority     string                      `yaml:"priority,omitempty" json:"priority,omitempty"`
	UpdateAlerts bool                        `yaml:"update_alerts,omitempty" json:"update_alerts,omitempty"`
	Entity       string                      `yaml:"entity,omitempty" json:"entity,omitempty"`
	Actions      string                      `yaml:"actions,omitempty" json:"actions,omitempty"`
}

var DefaultOpsGenieConfig = OpsGenieConfig{
	NotifierConfig: NotifierConfig{VSendResolved: true},
	Message:        `{{ template "opsgenie.default.message" . }}`,
	Description:    `{{ template "opsgenie.default.description" . }}`,
	Source:         `{{ template "opsgenie.default.source" . }}`,
}

func (c *OpsGenieConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultOpsGenieConfig
	type plain OpsGenieConfig
	return unmarshal((*plain)(c))
}

// --- Webhook ---

type WebhookConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	URL        SecretTemplateURL           `yaml:"url,omitempty" json:"url,omitempty"`
	URLFile    string                      `yaml:"url_file,omitempty" json:"url_file,omitempty"`
	MaxAlerts  uint64                      `yaml:"max_alerts,omitempty" json:"max_alerts,omitempty"`
	Timeout    time.Duration               `yaml:"timeout,omitempty" json:"timeout"`
}

var DefaultWebhookConfig = WebhookConfig{
	NotifierConfig: NotifierConfig{VSendResolved: true},
}

func (c *WebhookConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultWebhookConfig
	type plain WebhookConfig
	return unmarshal((*plain)(c))
}

// --- MS Teams / MS Teams V2 ---

type MSTeamsConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	WebhookURL     *SecretURL                  `yaml:"webhook_url,omitempty" json:"webhook_url,omitempty"`
	WebhookURLFile string                      `yaml:"webhook_url_file,omitempty" json:"webhook_url_file,omitempty"`
	Title          string                      `yaml:"title,omitempty" json:"title,omitempty"`
	Summary        string                      `yaml:"summary,omitempty" json:"summary,omitempty"`
	Text           string                      `yaml:"text,omitempty" json:"text,omitempty"`
}

var DefaultMSTeamsConfig = MSTeamsConfig{
	NotifierConfig: NotifierConfig{VSendResolved: true},
	Title:          `{{ template "msteams.default.title" . }}`,
	Summary:        `{{ template "msteams.default.summary" . }}`,
	Text:           `{{ template "msteams.default.text" . }}`,
}

func (c *MSTeamsConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultMSTeamsConfig
	type plain MSTeamsConfig
	return unmarshal((*plain)(c))
}

type MSTeamsV2Config struct {
	NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	WebhookURL     *SecretURL                  `yaml:"webhook_url,omitempty" json:"webhook_url,omitempty"`
	WebhookURLFile string                      `yaml:"webhook_url_file,omitempty" json:"webhook_url_file,omitempty"`
	Title          string                      `yaml:"title,omitempty" json:"title,omitempty"`
	Text           string                      `yaml:"text,omitempty" json:"text,omitempty"`
}

var DefaultMSTeamsV2Config = MSTeamsV2Config{
	NotifierConfig: NotifierConfig{VSendResolved: true},
	Title:          `{{ template "msteamsv2.default.title" . }}`,
	Text:           `{{ template "msteamsv2.default.text" . }}`,
}

func (c *MSTeamsV2Config) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultMSTeamsV2Config
	type plain MSTeamsV2Config
	return unmarshal((*plain)(c))
}

// --- Telegram ---

type TelegramConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig           *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APIUrl               *URL                        `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	BotToken             Secret                      `yaml:"bot_token,omitempty" json:"token,omitempty"`
	BotTokenFile         string                      `yaml:"bot_token_file,omitempty" json:"token_file,omitempty"`
	ChatID               int64                       `yaml:"chat_id,omitempty" json:"chat,omitempty"`
	MessageThreadID      int                         `yaml:"message_thread_id,omitempty" json:"message_thread_id,omitempty"`
	Message              string                      `yaml:"message,omitempty" json:"message,omitempty"`
	DisableNotifications bool                        `yaml:"disable_notifications,omitempty" json:"disable_notifications,omitempty"`
	ParseMode            string                      `yaml:"parse_mode,omitempty" json:"parse_mode,omitempty"`
}

var DefaultTelegramConfig = TelegramConfig{
	NotifierConfig:       NotifierConfig{VSendResolved: true},
	DisableNotifications: false,
	Message:              `{{ template "telegram.default.message" . }}`,
	ParseMode:            "HTML",
}

func (c *TelegramConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultTelegramConfig
	type plain TelegramConfig
	return unmarshal((*plain)(c))
}

// --- Additional receiver configs for schema compatibility ---

type DiscordConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	WebhookURL     *SecretURL                  `yaml:"webhook_url,omitempty" json:"webhook_url,omitempty"`
	WebhookURLFile string                      `yaml:"webhook_url_file,omitempty" json:"webhook_url_file,omitempty"`
	Title          string                      `yaml:"title,omitempty" json:"title,omitempty"`
	Message        string                      `yaml:"message,omitempty" json:"message,omitempty"`
	Content        string                      `yaml:"content,omitempty" json:"content,omitempty"`
}

type VictorOpsConfig struct {
	NotifierConfig    `yaml:",inline" json:",inline"`
	HTTPConfig        *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APIKey            Secret                      `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	APIKeyFile        string                      `yaml:"api_key_file,omitempty" json:"api_key_file,omitempty"`
	APIURL            *URL                        `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	RoutingKey        string                      `yaml:"routing_key,omitempty" json:"routing_key,omitempty"`
	MessageType       string                      `yaml:"message_type,omitempty" json:"message_type,omitempty"`
	StateMessage      string                      `yaml:"state_message,omitempty" json:"state_message,omitempty"`
	EntityDisplayName string                      `yaml:"entity_display_name,omitempty" json:"entity_display_name,omitempty"`
	MonitoringTool    string                      `yaml:"monitoring_tool,omitempty" json:"monitoring_tool,omitempty"`
	CustomFields      map[string]string           `yaml:"custom_fields,omitempty" json:"custom_fields,omitempty"`
}

type PushoverConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	UserKey        Secret                      `yaml:"user_key,omitempty" json:"user_key,omitempty"`
	UserKeyFile    string                      `yaml:"user_key_file,omitempty" json:"user_key_file,omitempty"`
	Token          Secret                      `yaml:"token,omitempty" json:"token,omitempty"`
	TokenFile      string                      `yaml:"token_file,omitempty" json:"token_file,omitempty"`
	Title          string                      `yaml:"title,omitempty" json:"title,omitempty"`
	Message        string                      `yaml:"message,omitempty" json:"message,omitempty"`
	URL            string                      `yaml:"url,omitempty" json:"url,omitempty"`
	URLTitle       string                      `yaml:"url_title,omitempty" json:"url_title,omitempty"`
	Sound          string                      `yaml:"sound,omitempty" json:"sound,omitempty"`
	Priority       string                      `yaml:"priority,omitempty" json:"priority,omitempty"`
	Retry          model.Duration              `yaml:"retry,omitempty" json:"retry,omitempty"`
	Expire         model.Duration              `yaml:"expire,omitempty" json:"expire,omitempty"`
	HTML           bool                        `yaml:"html,omitempty" json:"html,omitempty"`
}

type WechatConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APISecret      Secret                      `yaml:"api_secret,omitempty" json:"api_secret,omitempty"`
	APIURL         *URL                        `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	CorpID         string                      `yaml:"corp_id,omitempty" json:"corp_id,omitempty"`
	Message        string                      `yaml:"message,omitempty" json:"message,omitempty"`
	MessageType    string                      `yaml:"message_type,omitempty" json:"message_type,omitempty"`
	AgentID        string                      `yaml:"agent_id,omitempty" json:"agent_id,omitempty"`
	ToUser         string                      `yaml:"to_user,omitempty" json:"to_user,omitempty"`
	ToParty        string                      `yaml:"to_party,omitempty" json:"to_party,omitempty"`
	ToTag          string                      `yaml:"to_tag,omitempty" json:"to_tag,omitempty"`
}

type SNSConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APIUrl         string                      `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	TopicARN       string                      `yaml:"topic_arn,omitempty" json:"topic_arn,omitempty"`
	PhoneNumber    string                      `yaml:"phone_number,omitempty" json:"phone_number,omitempty"`
	TargetARN      string                      `yaml:"target_arn,omitempty" json:"target_arn,omitempty"`
	Subject        string                      `yaml:"subject,omitempty" json:"subject,omitempty"`
	Message        string                      `yaml:"message,omitempty" json:"message,omitempty"`
	Attributes     map[string]string           `yaml:"attributes,omitempty" json:"attributes,omitempty"`
}

type WebexConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APIURL         *URL                        `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	Message        string                      `yaml:"message,omitempty" json:"message,omitempty"`
	RoomID         string                      `yaml:"room_id,omitempty" json:"room_id,omitempty"`
}

type JiraConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APIURL         *URL                        `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	Project        string                      `yaml:"project,omitempty" json:"project,omitempty"`
	IssueType      string                      `yaml:"issue_type,omitempty" json:"issue_type,omitempty"`
	Priority       string                      `yaml:"priority,omitempty" json:"priority,omitempty"`
	Summary        string                      `yaml:"summary,omitempty" json:"summary,omitempty"`
	Description    string                      `yaml:"description,omitempty" json:"description,omitempty"`
	Labels         []string                    `yaml:"labels,omitempty" json:"labels,omitempty"`
}

type RocketchatConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	APIURL         *URL                        `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	Token          Secret                      `yaml:"token,omitempty" json:"token,omitempty"`
	TokenID        Secret                      `yaml:"token_id,omitempty" json:"token_id,omitempty"`
	Channel        string                      `yaml:"channel,omitempty" json:"channel,omitempty"`
	Color          string                      `yaml:"color,omitempty" json:"color,omitempty"`
	Title          string                      `yaml:"title,omitempty" json:"title,omitempty"`
	TitleLink      string                      `yaml:"title_link,omitempty" json:"title_link,omitempty"`
	Text           string                      `yaml:"text,omitempty" json:"text,omitempty"`
}

type MattermostConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	WebhookURL     *SecretURL                  `yaml:"webhook_url,omitempty" json:"webhook_url,omitempty"`
	Channel        string                      `yaml:"channel,omitempty" json:"channel,omitempty"`
	Username       string                      `yaml:"username,omitempty" json:"username,omitempty"`
	Text           string                      `yaml:"text,omitempty" json:"text,omitempty"`
}

// ZAPConfig configures native Hanzo ZAP alert dispatch.
type ZAPConfig struct {
	NotifierConfig `yaml:",inline" json:",inline"`
	HTTPConfig     *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`
	Endpoint       SecretTemplateURL           `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Headers        map[string]string           `yaml:"headers,omitempty" json:"headers,omitempty"`
	Timeout        time.Duration               `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}
