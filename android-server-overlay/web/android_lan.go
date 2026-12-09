package web

import (
    "fmt"
    "net"
    "net/http"
    "net/netip"
)

func androidLANHandler(cidr string, next http.Handler) (http.Handler, error) {
    if cidr == "" {
        return next, nil
    }
    subnet, err := netip.ParsePrefix(cidr)
    if err != nil || !subnet.Addr().Is4() || !subnet.Addr().IsPrivate() {
        return nil, fmt.Errorf("invalid Android LAN subnet")
    }
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        peer, err := netip.ParseAddrPort(r.RemoteAddr)
        if err == nil && peer.Addr().Unmap().IsLoopback() {
            next.ServeHTTP(w, r)
            return
        }
        local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
        origin := r.Header.Get("Origin")
        if err != nil || !peer.Addr().Unmap().IsPrivate() || !subnet.Contains(peer.Addr().Unmap()) ||
            local == nil || r.Host != local.String() || (origin != "" && origin != "http://"+r.Host) {
            http.Error(w, "Android LAN access denied", http.StatusForbidden)
            return
        }
        next.ServeHTTP(w, r)
    }), nil
}
