package web

import (
    "context"
    "net"
    "net/http"
    "net/http/httptest"
    "testing"
)

func TestAndroidLAN(t *testing.T) {
    handler, err := androidLANHandler("192.168.18.8/24", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusNoContent)
    }))
    if err != nil { t.Fatal(err) }
    const local = "192.168.18.8:8092"
    for _, tc := range []struct{ peer, host, origin string; want int } {
        {"127.0.0.1:41000", "localhost:8092", "https://lampa.example", 204},
        {"192.168.18.9:41000", local, "", 204},
        {"192.168.18.9:41000", local, "http://"+local, 204},
        {"192.168.19.9:41000", local, "", 403},
        {"203.0.113.1:41000", local, "", 403},
        {"192.168.18.9:41000", "other.example:8092", "", 403},
        {"192.168.18.9:41000", local, "https://other.example", 403},
    } {
        req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/", nil)
        req.RemoteAddr = tc.peer
        req.Header.Set("Origin", tc.origin)
        req.Header.Set("X-Forwarded-For", "192.168.18.9")
        req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(192,168,18,8), Port: 8092}))
        rec := httptest.NewRecorder()
        handler.ServeHTTP(rec, req)
        if rec.Code != tc.want { t.Errorf("%s %s %s: got %d, want %d", tc.peer, tc.host, tc.origin, rec.Code, tc.want) }
    }
    if _, err := androidLANHandler("0.0.0.0/0", handler); err == nil {
        t.Error("accepted a non-private subnet")
    }
}
