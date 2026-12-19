package handlers

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

func TestZZ(t *testing.T) {
	f := newSecFixture(t, proposeTask(balloons), secText("ok"))
	f.on()
	id, hash := f.proposed(balloons)
	f.h.AuthDisabled = true
	rec := f.do(http.MethodPost, fmt.Sprintf("/approvals/%d/confirm", id), url.Values{"hash": {hash}})
	t.Log(rec.Code)
	rows, _ := f.env.DB.Query(`select action, actor_type, actor_ref, ingress, detail from audit_events`)
	for rows.Next() {
		var a, b, c, d, e string
		rows.Scan(&a, &b, &c, &d, &e)
		t.Log(a, b, c, d, e)
	}
	t.Log(f.logs.String())
}
