//go:build !linux

package main

import (
	"crypto/tls"
	"errors"
	"log"
)

func (s settings) watchFiles(_ *tls.Config) { log.Print("files require Linux inotify") }

type fileReceiver struct{}

func (s settings) receiveFiles(_ *tls.Conn, _ *fileReceiver) error {
	return errors.New("files require Linux")
}
