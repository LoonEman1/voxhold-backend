package realtime

// SetRolePermissionLoader is configured before accepting connections.
func (h *Hub) SetRolePermissionLoader(loader func(int64, int64) (int, error)) {
	h.rolePermissions = loader
}

// Permission revocation also applies to media already running.
func (h *Hub) RefreshRolePermissions(serverID int64) {
	if h.rolePermissions != nil {
		snapshot := append(h.clientsForServer(serverID), h.voice.retainedClients(serverID)...)
		userBits := make(map[int64]int)
		userErr := make(map[int64]error)
		for _, client := range snapshot {
			uid := client.UserID()
			if _, seen := userBits[uid]; seen {
				continue
			}
			bits, err := h.rolePermissions(serverID, uid)
			userBits[uid] = bits
			userErr[uid] = err
		}
		h.channelAccessMu.Lock()
		clients := append(h.clientsForServer(serverID), h.voice.retainedClients(serverID)...)
		for _, client := range clients {
			uid := client.UserID()
			bits, seen := userBits[uid]
			err := userErr[uid]
			if !seen {
				bits, err = h.rolePermissions(serverID, uid)
				userBits[uid] = bits
				userErr[uid] = err
			}
			unlock := h.mediaTransitions.Lock(uid)
			if err != nil || bits&4 == 0 {
				if current, ok := h.voice.current(client); ok && current.ServerID == serverID {
					h.leaveVoiceForServer(client, serverID)
					h.SendToConnection(client.ConnectionID(), OutgoingEvent{Type: EventVoiceWebRTCClosed, Data: VoiceWebRTCClosedData{Reason: "voice permission was revoked"}})
				}
			} else if bits&8 == 0 {
				if current, ok := h.voice.current(client); ok && current.ServerID == serverID && h.streams.isPublisher(client) {
					h.leaveStream(client, "stream permission was revoked")
				}
			}
			unlock()
		}
		h.channelAccessMu.Unlock()
	}
	h.RefreshChannelAccess(serverID)
}
