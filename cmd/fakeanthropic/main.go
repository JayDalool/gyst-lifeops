//go:build browsercheck

// Command fakeanthropic is a local stand-in for the Anthropic Messages API,
// for browser checks only (#243). It is built only with -tags browsercheck,
// binds to loopback only and returns fictional foods.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
)

const foods = `{"items":[` +
	`{"name":"Test lentil stew","role":"main","est_grams":250,"est_kcal":350,"est_protein_g":14,"est_carbs_g":40,"est_fat_g":14,"confidence":0.8,"visible":true,"notes":"Fictional"},` +
	`{"name":"Test flatbread","role":"side","est_grams":null,"est_kcal":null,"est_protein_g":null,"est_carbs_g":null,"est_fat_g":null,"confidence":0.6,"visible":true,"notes":""}],` +
	`"uncertainties":["Fictional reply from the fake provider"],"questions":[]}`

// maxModelBytes caps the echoed model name; anything longer or empty becomes
// "fake" so the reply stays small and the meter prices nothing odd.
const maxModelBytes = 64

// message builds the reply with json.Marshal. It echoes the requested model
// (GYST-305): the spend meter prices a reply by its served model, and a fixed
// "fake" resolved to no price, so every row settled unclear and three photos
// in a row paused AI.
func message(model, text string) string {
	if model == "" || len(model) > maxModelBytes {
		model = "fake"
	}
	type block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type usage struct {
		In  int `json:"input_tokens"`
		Out int `json:"output_tokens"`
	}
	reply := struct {
		ID         string  `json:"id"`
		Type       string  `json:"type"`
		Role       string  `json:"role"`
		Model      string  `json:"model"`
		StopReason string  `json:"stop_reason"`
		Content    []block `json:"content"`
		Usage      usage   `json:"usage"`
	}{"msg_fake", "message", "assistant", model, "end_turn", []block{{"text", text}}, usage{1, 1}}
	b, _ := json.Marshal(reply)
	return string(b)
}

// newHandler is the fake's one route, split out of main so a test can drive it.
func newHandler(mode string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		// Only the model name is printed, so a browser check can see which
		// model the app asked for. The image and prompt are never logged.
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		log.Printf("request: model=%q", req.Model)
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "credit":
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"billing_error","message":"fictional"}}`)
		case "spend":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"You have reached your specified API usage limits (fictional)"}}`)
		default:
			if strings.Contains(string(body), "json_schema") {
				_, _ = io.WriteString(w, message(req.Model, foods))
			} else {
				_, _ = io.WriteString(w, message(req.Model, "Fictional coach reply."))
			}
		}
	})
	return mux
}

func main() {
	port := flag.Int("port", 0, "loopback port (0 picks one)")
	mode := flag.String("mode", "ok", "ok, credit or spend")
	flag.Parse()
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("http://%s/\n", ln.Addr())
	log.Fatal(http.Serve(ln, newHandler(*mode)))
}
