// Package addresshub publishes an authenticated reporter's public IPv4 address.
// It is independent of cnetwork's local control API and proxy data path.
package addresshub

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	Listen      string `json:"listen"`
	CertFile    string `json:"certFile"`
	KeyFile     string `json:"keyFile"`
	StateFile   string `json:"stateFile"`
	Endpoint    string `json:"endpoint"`
	ProxyPort   int    `json:"proxyPort"`
	ReportToken string `json:"reportToken"`
	ReadToken   string `json:"readToken"`
	// HistoryFile 是 IP 变更历史文件，可选。
	// 留空时放在 stateFile 同目录下的 history.json —— 那个目录本来就可写
	// （systemd 的 ReadWritePaths 已放行），老配置不用改就能用。
	HistoryFile string `json:"historyFile,omitempty"`
	// ClientIPTTLSeconds 是访问白名单里设备 IP 的有效期（秒），可选。
	// 某个 IP 超过这么久没有再上报，就移出白名单（设备换 IP 后旧 IP 的保留时间）。0 表示默认 43200 秒（12 小时）。
	// 取值 30–86400。太短：网络抖动几分钟就会被拒；太长：设备离开后旧 IP 被别人分到的风险变大。
	ClientIPTTLSeconds int `json:"clientIPTTLSeconds,omitempty"`
}

// HistoryPath 返回实际使用的历史文件路径。
func (c Config) HistoryPath() string {
	if c.HistoryFile != "" {
		return c.HistoryFile
	}
	return filepath.Join(filepath.Dir(c.StateFile), "history.json")
}

func LoadConfig(path string) (Config, error) {
	var c Config
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 16385))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return c, err
	}
	if d.Decode(new(any)) != io.EOF {
		return c, fmt.Errorf("config must contain exactly one JSON object")
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	if c.CertFile == "" || c.KeyFile == "" || c.StateFile == "" {
		return fmt.Errorf("certFile, keyFile and stateFile are required")
	}
	if len(c.Endpoint) < 1 || len(c.Endpoint) > 48 || strings.Trim(c.Endpoint, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return fmt.Errorf("invalid endpoint name")
	}
	if c.ProxyPort < 1 || c.ProxyPort > 65535 {
		return fmt.Errorf("invalid proxy port")
	}
	for _, token := range []string{c.ReportToken, c.ReadToken} {
		b, err := hex.DecodeString(token)
		if err != nil || len(b) != 32 {
			return fmt.Errorf("tokens must be 32 random bytes encoded as 64 hex characters")
		}
	}
	if c.ClientIPTTLSeconds != 0 && (c.ClientIPTTLSeconds < 30 || c.ClientIPTTLSeconds > 86400) {
		return fmt.Errorf("clientIPTTLSeconds must be between 30 and 86400")
	}
	if c.ReportToken == c.ReadToken {
		return fmt.Errorf("report and read tokens must differ")
	}
	return nil
}

func tokenHash(token string) [32]byte { return sha256.Sum256([]byte(token)) }
func matchToken(got string, want [32]byte) bool {
	h := tokenHash(got)
	return subtle.ConstantTimeCompare(h[:], want[:]) == 1
}
func randomToken() (string, error) {
	var b [32]byte
	_, err := rand.Read(b[:])
	return hex.EncodeToString(b[:]), err
}

// AtomicWrite makes a complete new snapshot visible or leaves the previous one intact.
func AtomicWrite(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".addresshub-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
