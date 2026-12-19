// Package tutk speaks ThroughTek Kalay (TUTK), the P2P protocol of many
// consumer cameras (Owlet, Wyze, Roku), over the LAN: IOTC discovery and
// session, the DTLS-protected AV channel, AV login, IO control messages and
// frame reassembly. It is go2rtc's pure Go implementation (pkg/tutk and
// pkg/tutk/dtls), so no ThroughTek SDK is needed. Only direct LAN
// connections are supported, not ThroughTek's relay servers.
package tutk
