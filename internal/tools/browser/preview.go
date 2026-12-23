package browser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type Page struct {
	ID    string `json:"targetId"`
	Title string `json:"title"`
	Type  string `json:"type"`
}

// Preview only accepts a page ID from the managed loopback browser. Do not
// relay CDP URLs, cookies, page URLs or arbitrary protocol messages to the UI.
func preview(ctx context.Context, dir, target string, status *Status) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	endpoint, err := localEndpoint(dir)
	if err != nil {
		return errors.New("请先打开工作台浏览器")
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	conn, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPClient: client})
	if resp != nil && resp.Body != nil {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return errors.New("无法连接工作台浏览器，请确认 Chrome 正在运行")
	}
	defer conn.CloseNow()
	conn.SetReadLimit(5 << 20)
	id := 0
	call := func(method, session string, params map[string]any, result any) error {
		id++
		req := map[string]any{"id": id, "method": method, "params": params}
		if session != "" {
			req["sessionId"] = session
		}
		if err := wsjson.Write(ctx, conn, req); err != nil {
			return err
		}
		for {
			var reply struct {
				ID     int
				Result json.RawMessage
				Error  json.RawMessage
			}
			if err := wsjson.Read(ctx, conn, &reply); err != nil {
				return err
			}
			if reply.ID != id {
				continue
			}
			if reply.Error != nil {
				return errors.New("标签页不可预览，请重新选择")
			}
			return json.Unmarshal(reply.Result, result)
		}
	}
	var targets struct{ TargetInfos []Page }
	if err := call("Target.getTargets", "", map[string]any{}, &targets); err != nil {
		return err
	}
	found := false
	for _, page := range targets.TargetInfos {
		if page.Type == "page" {
			status.Pages = append(status.Pages, page)
			if page.ID == target {
				found = true
			}
		}
	}
	if target == "" {
		return nil
	}
	if !found {
		return errors.New("标签页已关闭")
	}
	var attach struct{ SessionID string }
	if err := call("Target.attachToTarget", "", map[string]any{"targetId": target, "flatten": true}, &attach); err != nil {
		return err
	}
	var shot struct{ Data string }
	if err := call("Page.captureScreenshot", attach.SessionID, map[string]any{"format": "jpeg", "quality": 60}, &shot); err != nil {
		return err
	}
	status.JPEG = shot.Data
	return nil
}
