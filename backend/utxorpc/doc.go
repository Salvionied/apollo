// Package utxorpc implements the Apollo chain backend on top of the UTxO RPC
// protocol. It prefers the utxorpc.v1 services, the only ones that carry the
// Dijkstra fields, and falls back to v1beta and then v1alpha for servers that
// expose only the older ones.
package utxorpc
