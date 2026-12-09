package torrent

// RefreshPrioritizedRequests discards in-flight requests whose pieces are no
// longer wanted and lets newly prioritized pieces enter the request pipeline.
// Call this after a consumer changes its download window.
func (t *Torrent) RefreshPrioritizedRequests() {
	t.cl.lock()
	defer t.cl.unlock()

	for c := range t.conns {
		for r := range c.requests {
			if !t.wantPieceIndex(pieceIndex(r.Index)) {
				c.postCancel(r)
			}
		}
		// A single slow outstanding chunk can otherwise leave the refill
		// threshold at zero, even when there are newly requested pieces.
		c.requestsLowWater = len(c.requests)
		c.updateRequests()
	}
}

