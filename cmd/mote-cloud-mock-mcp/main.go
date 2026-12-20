// Command mote-cloud-mock-mcp is a tiny Streamable HTTP MCP server used by the
// local demo and E2E tests. Configure it from the personal center with the URL
// http://mock-mcp:8090/mcp (inside the compose network).
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type weatherArgs struct {
	City string `json:"city" jsonschema:"城市名称，例如 深圳"`
}

type weatherResult struct {
	City         string `json:"city"`
	Condition    string `json:"condition"`
	TemperatureC int    `json:"temperature_c"`
	Wind         string `json:"wind"`
	Advisory     string `json:"advisory"`
	UpdatedAt    string `json:"updated_at"`
}

type fxArgs struct {
	Currency string `json:"currency" jsonschema:"三位货币代码，例如 USD"`
}

type fxResult struct {
	Currency string  `json:"currency"`
	RateCNY  float64 `json:"rate_cny"`
	AsOf     string  `json:"as_of"`
	Source   string  `json:"source"`
}

func main() {
	addr := os.Getenv("MOCK_MCP_LISTEN")
	if addr == "" {
		addr = ":8090"
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "mote-cloud-demo-mcp", Version: "1.0.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_weather",
		Description: "查询指定城市的天气概况（演示数据）",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in weatherArgs) (*mcp.CallToolResult, weatherResult, error) {
		city := in.City
		if city == "" {
			city = "深圳"
		}
		conditions := []string{"晴间多云", "多云", "晴", "阵雨"}
		idx := int(time.Now().Unix()/3600) % len(conditions)
		out := weatherResult{
			City: city, Condition: conditions[idx], TemperatureC: 22 + idx*2, Wind: "东南风 3 级",
			Advisory: "适合外出；这是 Mote Cloud 演示 MCP 返回的模拟天气数据。", UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		}
		return nil, out, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "lookup_exchange_rate",
		Description: "查询货币兑人民币参考汇率（演示数据）",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in fxArgs) (*mcp.CallToolResult, fxResult, error) {
		currency := in.Currency
		rate := 7.12
		switch currency {
		case "", "USD":
			currency, rate = "USD", 7.12
		case "EUR":
			rate = 7.74
		case "HKD":
			rate = 0.915
		case "JPY":
			rate = 0.047
		}
		return nil, fxResult{Currency: currency, RateCNY: rate, AsOf: time.Now().UTC().Format("2006-01-02"), Source: "Mote Cloud demo MCP"}, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", handler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	log.Printf("mote-cloud-mock-mcp listening on %s (endpoint /mcp)", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
