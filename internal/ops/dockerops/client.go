// Package dockerops 是「容器运维」能力：通过 Docker Engine API 查看本 compose
// 里几个固定容器的状态、日志，并重启 server 容器让新的 .env 生效。
//
// ## 为什么不用 Docker SDK
//
// 本仓需要的 API 只有三个（list / logs / restart），用标准库直连 unix socket
// 就能实现，不需要引入体积庞大的 docker/docker SDK 依赖（AGENTS.md 的依赖策略：
// 能不引入的依赖就不引入，否则要承担删除义务）。
//
// ## 三条硬安全边界（改前必读）
//
//  1. **固定容器白名单**：只操作本 compose 里声明的四个容器，
//     **绝不**接受请求里的任意容器名——否则管理端点就等价于宿主机 root
//     （docker.sock 的权限），能启停/读取宿主机上任何容器。
//  2. **只读 + 单一写操作**：只允许 list / logs / restart。
//     不提供 start/stop/rm/exec/create——那两条路通向宿主机任意命令执行。
//  3. **重启只允许 server**：postgres/redis/minio 的数据都在 volume 里，
//     但重启它们会让依赖服务短暂不可用；而「改 .env 让配置生效」只需要
//     重建 server。把重启范围锁死在 server，把误操作面降到最小。
package dockerops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultSocket 是 Docker Engine 的 Unix socket 路径（容器内挂载点）。
const DefaultSocket = "/var/run/docker.sock"

// ManagedContainer 是本 compose 里受管理的容器名。
type ManagedContainer string

const (
	ContainerServer   ManagedContainer = "nongyu-server"
	ContainerPostgres ManagedContainer = "nongyu-postgres"
	ContainerRedis    ManagedContainer = "nongyu-redis"
	ContainerMinIO    ManagedContainer = "nongyu-minio"
)

// managedSet 是白名单本体。任何不在其中的名字一律拒绝。
var managedSet = map[ManagedContainer]bool{
	ContainerServer: true, ContainerPostgres: true,
	ContainerRedis: true, ContainerMinIO: true,
}

// IsManaged 判定一个容器名是否在本 compose 的管理范围内。
func IsManaged(name string) bool {
	return managedSet[ManagedContainer(name)]
}

// Client 是 Docker Engine API 的最小客户端。
type Client struct {
	http *http.Client
	// timeout 是单次 API 调用上限；重启容器可能要几秒，单独放宽。
	timeout time.Duration
}

// New 构造客户端，只连本地 unix socket。
func New(socket string) *Client {
	if socket == "" {
		socket = DefaultSocket
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		// unix socket 不走代理：避免环境里的 HTTP_PROXY 把它劫持走。
		Proxy: nil,
	}
	return &Client{
		http:    &http.Client{Transport: transport},
		timeout: 30 * time.Second,
	}
}

// Available 探测 Docker 是否可达（用于装配时决定是否挂路由）。
func (c *Client) Available(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/_ping", nil)
	if err != nil {
		return false
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// ContainerView 是一个容器的当前状态。
type ContainerView struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	Status  string `json:"status"`
	State   string `json:"state"`
	Healthy bool   `json:"healthy"`
}

// List 返回白名单内容器的状态。
//
// 用 Docker API 的 `GET /containers/json?all=1&filters=...` 一次取回，
// 然后**在 Go 侧再按白名单过滤一遍**：即使 Docker 侧 filters 写错，
// 也不会把宿主机别的容器泄漏给管理端。
func (c *Client) List(ctx context.Context) ([]ContainerView, error) {
	var raw []struct {
		Names  []string `json:"Names"`
		Image  string   `json:"Image"`
		State  string   `json:"State"`
		Status string   `json:"Status"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/containers/json?all=1", nil, &raw); err != nil {
		return nil, err
	}

	out := make([]ContainerView, 0, len(managedSet))
	for _, it := range raw {
		name := ""
		for _, n := range it.Names {
			n = strings.TrimPrefix(n, "/")
			if IsManaged(n) {
				name = n
				break
			}
		}
		if name == "" {
			continue // 白名单外：直接跳过，绝不返回
		}
		healthy := false
		if strings.Contains(strings.ToLower(it.Status), "healthy") {
			healthy = true
		}
		out = append(out, ContainerView{
			Name: name, Image: it.Image, State: it.State,
			Status: it.Status, Healthy: healthy,
		})
	}
	// 固定顺序，管理台列表不随机跳动。
	sortViews(out)
	return out, nil
}

func sortViews(v []ContainerView) {
	order := map[string]int{
		string(ContainerServer): 0, string(ContainerPostgres): 1,
		string(ContainerRedis): 2, string(ContainerMinIO): 3,
	}
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && order[v[j].Name] < order[v[j-1].Name]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// Logs 读取某容器的尾部日志。
//
// Docker API: GET /containers/{id}/logs?stdout=1&stderr=1&tail=N
// 返回的是 **多路复用帧**（前 8 字节头 + payload），不是纯文本。
// 这里复用 Docker 官方的帧格式解析（8 字节头：type + 3 字节保留 + 4 字节长度）。
func (c *Client) Logs(ctx context.Context, name string, tail int) (string, error) {
	if !IsManaged(name) {
		return "", fmt.Errorf("dockerops: 容器 %q 不在管理白名单内", name)
	}
	if tail <= 0 || tail > 1000 {
		tail = 200
	}
	path := fmt.Sprintf("/containers/%s/logs?stdout=1&stderr=1&tail=%d", url.PathEscape(name), tail)
	raw, err := c.doRaw(ctx, http.MethodGet, path)
	if err != nil {
		return "", err
	}
	return demuxFrames(raw), nil
}

// LogQuery 是「统一日志」的只读筛选条件。
//
// 服务器上的运行日志统一由 Docker json-file 驱动落在
// /var/lib/docker/containers/<id>/<id>-json.log，通过 Docker Engine API
// 的 /containers/{name}/logs 按同一口径读取；这里不新增任何日志写入。
type LogQuery struct {
	// Containers 是已通过 IsManaged 白名单校验的容器名；空表示全部受管理容器。
	Containers []string
	// Tail 是每个容器从尾部取的行数（1..1000），默认 200。
	Tail int
	// Since / Until 是可选时间窗（含边界），传给 Docker API 的 since/until 参数。
	Since time.Time
	Until time.Time
	// Keyword 是大小写不敏感的子串筛选。
	Keyword string
	// Level 是可选级别筛选（INFO / WARN / ERROR / DEBUG，大小写不敏感）。
	Level string
	// Limit 是最终返回行数上限（1..1000），默认 200。
	Limit int
}

// LogLine 是一行统一日志，带来源容器名。
type LogLine struct {
	Container string `json:"container"`
	Line      string `json:"line"`
}

// LogsQuery 按条件读取统一日志。
//
// 白名单在入口与 Client.Logs 两处都校验（纵深防御）；返回 truncated=true
// 表示有行被 Limit 截掉。keyword/level 在 Docker 的 tail 之后过滤，
// 因此被筛掉的行不占最终 Limit，但受每个容器的 Tail 上限约束。
func (c *Client) LogsQuery(ctx context.Context, q LogQuery) ([]LogLine, bool, error) {
	tail := q.Tail
	if tail <= 0 || tail > 1000 {
		tail = 200
	}
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	names := q.Containers
	if len(names) == 0 {
		names = []string{
			string(ContainerServer), string(ContainerPostgres),
			string(ContainerRedis), string(ContainerMinIO),
		}
	}
	for _, name := range names {
		if !IsManaged(name) {
			return nil, false, fmt.Errorf("dockerops: 容器 %q 不在管理白名单内", name)
		}
	}

	keyword := strings.ToLower(q.Keyword)
	level := strings.ToUpper(q.Level)
	out := make([]LogLine, 0, limit)
	for _, name := range names {
		v := url.Values{}
		v.Set("stdout", "1")
		v.Set("stderr", "1")
		v.Set("tail", strconv.Itoa(tail))
		if !q.Since.IsZero() {
			v.Set("since", strconv.FormatInt(q.Since.Unix(), 10))
		}
		if !q.Until.IsZero() {
			v.Set("until", strconv.FormatInt(q.Until.Unix(), 10))
		}
		raw, err := c.doRaw(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/logs?"+v.Encode())
		if err != nil {
			return nil, false, err
		}
		for _, line := range strings.Split(strings.TrimRight(demuxFrames(raw), "\n"), "\n") {
			if line == "" {
				continue
			}
			if keyword != "" && !strings.Contains(strings.ToLower(line), keyword) {
				continue
			}
			if level != "" && !strings.Contains(strings.ToUpper(line), level) {
				continue
			}
			out = append(out, LogLine{Container: name, Line: line})
		}
	}
	truncated := len(out) > limit
	if truncated {
		out = out[len(out)-limit:] // 保留最新若干行
	}
	return out, truncated, nil
}

// demuxFrames 解析 Docker 的 stdout/stderr 多路复用帧。
//
// 若容器 TTY=true，Docker 返回的是裸文本（没有帧头），这时直接返回原文。
func demuxFrames(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var out strings.Builder
	for i := 0; i+8 <= len(raw); {
		size := int(raw[i+4])<<24 | int(raw[i+5])<<16 | int(raw[i+6])<<8 | int(raw[i+7])
		// 帧头合法：第 1 字节是 1(stdout)/2(stderr)，2..4 字节为 0。
		if size < 0 || i+8+size > len(raw) || (raw[i] != 1 && raw[i] != 2) ||
			raw[i+1] != 0 || raw[i+2] != 0 || raw[i+3] != 0 {
			// 不是帧格式（TTY 容器的裸输出），原样返回。
			return string(raw)
		}
		out.Write(raw[i+8 : i+8+size])
		i += 8 + size
	}
	return out.String()
}

// RestartServer 重启 server 容器（唯一允许的写操作）。
//
// 用 Docker API 的 POST /containers/{id}/restart?t=5（先优雅停止 5 秒）。
// 数据都在 volume 里，重启不丢；这次重启会让容器加载新的 .env。
func (c *Client) RestartServer(ctx context.Context, waitSeconds int) error {
	if waitSeconds <= 0 || waitSeconds > 30 {
		waitSeconds = 5
	}
	path := fmt.Sprintf("/containers/%s/restart?t=%d", url.PathEscape(string(ContainerServer)), waitSeconds)
	return c.doJSON(ctx, http.MethodPost, path, nil, nil)
}

// doJSON 发请求并把响应 JSON 解到 out（out=nil 表示丢弃响应）。
func (c *Client) doJSON(ctx context.Context, method, path string, body io.Reader, out any) error {
	raw, err := c.doRawWithMethod(ctx, method, path, body)
	if err != nil {
		return err
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("dockerops: 解析 Docker 响应失败：%w", err)
	}
	return nil
}

func (c *Client) doRaw(ctx context.Context, method, path string) ([]byte, error) {
	return c.doRawWithMethod(ctx, method, path, nil)
}

func (c *Client) doRawWithMethod(ctx context.Context, method, path string, body io.Reader) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dockerops: 调用 Docker API 失败：%w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 错误体可能含宿主机路径等信息，只回状态码与简短文本，不回显原文。
		return nil, fmt.Errorf("dockerops: Docker API 返回 %d", resp.StatusCode)
	}
	return raw, nil
}
