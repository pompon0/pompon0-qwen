// Package io provides context-cancellable I/O on sockets, pipes, and FIFOs.
// Operations duplicate a descriptor only when they need to wait. Keep the
// original descriptor nonblocking.
package io
