package addresshub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func (c Config) AdminSocketPath() string {
	return filepath.Join(filepath.Dir(c.StateFile), "admin.sock")
}

// ListenAdmin uses filesystem permissions instead of the public API's tokens.
// The service account and root can administer the address; remote clients cannot.
func (h *Hub) ListenAdmin() (net.Listener, error) {
	path := h.cfg.AdminSocketPath()
	if st, err := os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("admin socket path is not a socket: %s", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("admin socket is already in use: %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("cannot check admin socket: %w", err)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func (h *Hub) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, h.Snapshot())
	})
	mux.HandleFunc("GET /history", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{"endpoint": h.cfg.Endpoint, "entries": h.History()})
	})
	mux.HandleFunc("POST /ip", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IP string `json:"ip"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			failure(w, 400, "expected a JSON object containing ip")
			return
		}
		if dec.Decode(new(any)) != io.EOF {
			failure(w, 400, "expected exactly one JSON object")
			return
		}
		state, err := h.SetManualIP(body.IP)
		if errors.Is(err, ErrInvalidIP) {
			failure(w, 422, err.Error())
			return
		}
		if err != nil {
			failure(w, 503, "cannot persist address; retry later")
			return
		}
		respond(w, 200, state)
	})

	// 以下是访问白名单的管理接口（见 access.go），同样只在本机 admin.sock 上提供。
	// GET /access：设备、手动条目和此刻生效的完整名单。
	mux.HandleFunc("GET /access", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, h.AccessView())
	})
	// POST /devices {"name":"laptop"}：登记设备，返回令牌明文（只出现这一次）。
	mux.HandleFunc("POST /devices", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"name"`
		}
		if !decodeAdminBody(w, r, &body) {
			return
		}
		token, err := h.AddDevice(body.Name)
		if err != nil {
			accessFailure(w, err)
			return
		}
		respond(w, 200, map[string]string{"name": body.Name, "deviceToken": token})
	})
	// POST /devices/remove {"name":"laptop"}：删除设备，令牌立即失效。
	mux.HandleFunc("POST /devices/remove", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"name"`
		}
		if !decodeAdminBody(w, r, &body) {
			return
		}
		if err := h.RemoveDevice(body.Name); err != nil {
			accessFailure(w, err)
			return
		}
		respond(w, 200, map[string]string{"removed": body.Name})
	})
	// POST /devices/ip/remove {"ip":"203.0.113.7"}：立即删掉某个设备 IP（不等有效期）。
	mux.HandleFunc("POST /devices/ip/remove", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IP string `json:"ip"`
		}
		if !decodeAdminBody(w, r, &body) {
			return
		}
		devices, err := h.RemoveDeviceIP(body.IP)
		if err != nil {
			// 包括写盘失败：那种情况下内存里已删掉，accessFailure 返回 503 提醒管理员。
			accessFailure(w, err)
			return
		}
		respond(w, 200, map[string]any{"removed": body.IP, "devices": devices})
	})
	// POST /allow {"cidr":"203.0.113.7","note":"办公室"}：加手动条目。
	mux.HandleFunc("POST /allow", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CIDR string `json:"cidr"`
			Note string `json:"note"`
		}
		if !decodeAdminBody(w, r, &body) {
			return
		}
		entry, err := h.AddManual(body.CIDR, body.Note)
		if err != nil {
			accessFailure(w, err)
			return
		}
		respond(w, 200, entry)
	})
	// POST /allow/remove {"cidr":"203.0.113.7"}：删手动条目。
	mux.HandleFunc("POST /allow/remove", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CIDR string `json:"cidr"`
		}
		if !decodeAdminBody(w, r, &body) {
			return
		}
		if err := h.RemoveManual(body.CIDR); err != nil {
			accessFailure(w, err)
			return
		}
		respond(w, 200, map[string]string{"removed": body.CIDR})
	})
	return mux
}

// decodeAdminBody 解析管理请求的 JSON 请求体（最多 1KB，不允许未知字段，只能有一个对象）。
// 解析失败时已写好 400 响应并返回 false，调用方直接 return。
func decodeAdminBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		failure(w, 400, "invalid JSON body")
		return false
	}
	if dec.Decode(new(any)) != io.EOF {
		failure(w, 400, "expected exactly one JSON object")
		return false
	}
	return true
}

// accessFailure 把白名单管理错误转成 HTTP 响应：
// 输入错误（名字非法、已存在、找不到、超上限）返回 422 并带原因；其他（写盘失败）返回 503。
func accessFailure(w http.ResponseWriter, err error) {
	for _, known := range []error{ErrInvalidDevice, ErrDeviceExists, ErrDeviceNotFound, ErrTooManyDevices,
		ErrInvalidCIDR, ErrInvalidNote, ErrEntryExists, ErrEntryNotFound, ErrTooManyEntries, ErrIPNotFound} {
		if errors.Is(err, known) {
			failure(w, 422, err.Error())
			return
		}
	}
	// 写盘失败时：登记设备会撤销（不发出重启后就失效的令牌）；删除设备、增删手动条目已在内存生效，
	// 但重启后会恢复成写盘前的样子。管理员看到这条错误应先排查磁盘再重做一次。
	failure(w, 503, "cannot persist access state: "+err.Error())
}
