//go:build !linux

package main

import (
	"crypto/tls"
	"errors"
	"log"
	"os"
)

func ownsBackupDir(os.FileInfo) bool { return false }

func (s settings) receiveBackup(wire) error { return errors.New("backup reception requires Linux") }

func (s settings) watchFiles(_ *tls.Config) { log.Print("files require Linux inotify") }

type fileReceiver struct{}

func (s settings) checkScope() error { return nil }

func space(string, int64) error { return errors.New("replication requires Linux") }
func (s settings) fileProof(bool) (string, error) {
	if s.Files == nil {
		return "", nil
	}
	return "", errors.New("files require Linux")
}

func (s settings) receiveFiles(_ *tls.Conn, _ *fileReceiver) error {
	return errors.New("files require Linux")
}
