package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Value == "" {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(node.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", node.Value, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) Value() time.Duration {
	return time.Duration(d)
}

type Config struct {
	DataDir   string         `yaml:"data_dir"`
	Log       LogConfig      `yaml:"log"`
	Telegram  TelegramConfig `yaml:"telegram"`
	Proxy     ProxyConfig    `yaml:"proxy"`
	Upstreams []Upstream     `yaml:"upstreams"`
}

type LogConfig struct {
	Level string `yaml:"level"`
}

type TelegramConfig struct {
	BotToken       string   `yaml:"bot_token"`
	AllowedChatIDs []int64  `yaml:"allowed_chat_ids"`
	PollTimeout    Duration `yaml:"poll_timeout"`
}

type ProxyConfig struct {
	SOCKS5 *SOCKS5 `yaml:"socks5,omitempty"`
}

type SOCKS5 struct {
	Enabled bool   `yaml:"enabled"`
	Host    string `yaml:"host"`
	Port    int    `yaml:"port"`
	User    string `yaml:"user"`
	Pass    string `yaml:"pass"`
}

type Upstream struct {
	Name     string           `yaml:"name"`
	Enabled  bool             `yaml:"enabled"`
	Telegram UpstreamTelegram `yaml:"telegram"`
	Proxy    ProxyConfig      `yaml:"proxy"`
	IMAP     IMAPConfig       `yaml:"imap"`
	SMTP     SMTPConfig       `yaml:"smtp"`
}

type UpstreamTelegram struct {
	ChatID        int64 `yaml:"chat_id"`
	NotifyNewMail bool  `yaml:"notify_new_mail"`
}

type IMAPConfig struct {
	Enabled        bool     `yaml:"enabled"`
	Host           string   `yaml:"host"`
	Port           int      `yaml:"port"`
	Secure         bool     `yaml:"secure"`
	User           string   `yaml:"user"`
	Pass           string   `yaml:"pass"`
	Folder         string   `yaml:"folder"`
	IdleRestart    Duration `yaml:"idle_restart"`
	ReconnectDelay Duration `yaml:"reconnect_delay"`
}

type SMTPConfig struct {
	Enabled bool   `yaml:"enabled"`
	Host    string `yaml:"host"`
	Port    int    `yaml:"port"`
	Secure  bool   `yaml:"secure"`
	User    string `yaml:"user"`
	Pass    string `yaml:"pass"`
	From    string `yaml:"from"`
	ReplyTo string `yaml:"reply_to"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("decode config %q: %w", path, err)
	}

	applyDefaults(&cfg)
	if err := validate(&cfg); err != nil {
		return nil, err
	}

	if !filepath.IsAbs(cfg.DataDir) {
		cfg.DataDir, err = filepath.Abs(cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("resolve data_dir %q: %w", cfg.DataDir, err)
		}
	}

	return &cfg, nil
}

func applyDefaults(cfg *Config) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		cfg.DataDir = "data"
	}
	if strings.TrimSpace(cfg.Log.Level) == "" {
		cfg.Log.Level = "info"
	}
	if cfg.Telegram.PollTimeout.Value() == 0 {
		cfg.Telegram.PollTimeout = Duration(30 * time.Second)
	}
	for i := range cfg.Upstreams {
		upstream := &cfg.Upstreams[i]
		if upstream.Telegram.ChatID == 0 && len(cfg.Telegram.AllowedChatIDs) > 0 {
			upstream.Telegram.ChatID = cfg.Telegram.AllowedChatIDs[0]
		}
		if strings.TrimSpace(upstream.IMAP.Folder) == "" {
			upstream.IMAP.Folder = "INBOX"
		}
		if upstream.IMAP.IdleRestart.Value() == 0 {
			upstream.IMAP.IdleRestart = Duration(25 * time.Minute)
		}
		if upstream.IMAP.ReconnectDelay.Value() == 0 {
			upstream.IMAP.ReconnectDelay = Duration(5 * time.Second)
		}
		if upstream.IMAP.Port == 0 {
			if upstream.IMAP.Secure {
				upstream.IMAP.Port = 993
			} else {
				upstream.IMAP.Port = 143
			}
		}
		if upstream.SMTP.Port == 0 {
			if upstream.SMTP.Secure {
				upstream.SMTP.Port = 465
			} else {
				upstream.SMTP.Port = 587
			}
		}
	}
	if cfg.Proxy.SOCKS5 != nil && cfg.Proxy.SOCKS5.Port == 0 {
		cfg.Proxy.SOCKS5.Port = 1080
	}
}

func validate(cfg *Config) error {
	if strings.TrimSpace(cfg.Telegram.BotToken) == "" {
		return errors.New("telegram.bot_token is required")
	}
	if len(cfg.Telegram.AllowedChatIDs) == 0 {
		return errors.New("telegram.allowed_chat_ids must contain at least one chat id")
	}
	if err := validateProxy("proxy.socks5", cfg.Proxy.SOCKS5); err != nil {
		return err
	}
	if len(cfg.Upstreams) == 0 {
		return errors.New("at least one upstream is required")
	}

	seen := make(map[string]struct{}, len(cfg.Upstreams))
	for i, upstream := range cfg.Upstreams {
		prefix := fmt.Sprintf("upstreams[%d]", i)
		name := strings.TrimSpace(upstream.Name)
		if name == "" {
			return fmt.Errorf("%s.name is required", prefix)
		}
		if _, ok := seen[name]; ok {
			return fmt.Errorf("duplicate upstream name %q", name)
		}
		seen[name] = struct{}{}
		if err := validateProxy(prefix+".proxy.socks5", upstream.Proxy.SOCKS5); err != nil {
			return err
		}
		if !upstream.Enabled {
			continue
		}
		if !upstream.IMAP.Enabled && !upstream.SMTP.Enabled {
			return fmt.Errorf("%s must enable imap or smtp", prefix)
		}
		if upstream.Telegram.ChatID == 0 {
			return fmt.Errorf("%s.telegram.chat_id is required", prefix)
		}
		if upstream.IMAP.Enabled {
			if err := validateIMAP(prefix+".imap", upstream.IMAP); err != nil {
				return err
			}
		}
		if upstream.SMTP.Enabled {
			if err := validateSMTP(prefix+".smtp", upstream.SMTP); err != nil {
				return err
			}
		}
	}

	return nil
}

func validateProxy(prefix string, cfg *SOCKS5) error {
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	if strings.TrimSpace(cfg.Host) == "" {
		return fmt.Errorf("%s.host is required", prefix)
	}
	if cfg.Port == 0 {
		cfg.Port = 1080
	}
	return nil
}

func validateIMAP(prefix string, cfg IMAPConfig) error {
	if strings.TrimSpace(cfg.Host) == "" {
		return fmt.Errorf("%s.host is required", prefix)
	}
	if strings.TrimSpace(cfg.User) == "" {
		return fmt.Errorf("%s.user is required", prefix)
	}
	if strings.TrimSpace(cfg.Pass) == "" {
		return fmt.Errorf("%s.pass is required", prefix)
	}
	return nil
}

func validateSMTP(prefix string, cfg SMTPConfig) error {
	if strings.TrimSpace(cfg.Host) == "" {
		return fmt.Errorf("%s.host is required", prefix)
	}
	if strings.TrimSpace(cfg.User) == "" {
		return fmt.Errorf("%s.user is required", prefix)
	}
	if strings.TrimSpace(cfg.Pass) == "" {
		return fmt.Errorf("%s.pass is required", prefix)
	}
	return nil
}
