package beeper

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/verificationhelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// sasFlow drives emoji verification with one of the owner's other Beeper
// devices. The emojis are written to a file; the owner compares them on their
// device, and an operator confirms by creating the confirm file.
type sasFlow struct {
	vh          *verificationhelper.VerificationHelper
	ours        id.VerificationTransactionID
	emojiPath   string
	confirmPath string
	done        chan error
	log         zerolog.Logger
}

func (s *sasFlow) VerificationRequested(ctx context.Context, txn id.VerificationTransactionID, from id.UserID, fromDevice id.DeviceID) {
	s.log.Info().Str("device", fromDevice.String()).Msg("verification requested by other device; accepting")
	// Callbacks run while the helper holds its transaction lock, so act
	// from a goroutine to avoid deadlocking.
	go func() {
		if err := s.vh.AcceptVerification(ctx, txn); err != nil {
			s.done <- fmt.Errorf("accept: %w", err)
		}
	}()
}

func (s *sasFlow) VerificationReady(ctx context.Context, txn id.VerificationTransactionID, otherDevice id.DeviceID, supportsSAS, supportsScanQRCode bool, qr *verificationhelper.QRCode) {
	s.log.Info().Str("device", otherDevice.String()).Bool("sas", supportsSAS).Msg("verification ready")
	if txn == s.ours && supportsSAS {
		go func() {
			if err := s.vh.StartSAS(ctx, txn); err != nil {
				s.done <- fmt.Errorf("start emoji verification: %w", err)
			}
		}()
	}
}

func (s *sasFlow) ShowSAS(ctx context.Context, txn id.VerificationTransactionID, emojis []rune, desc []string, decimals []int) {
	var b strings.Builder
	for i, e := range emojis {
		fmt.Fprintf(&b, "%c %s\n", e, desc[i])
	}
	_ = os.WriteFile(s.emojiPath, []byte(b.String()), 0o600)
	s.log.Info().Msg("emojis ready: " + strings.ReplaceAll(strings.TrimSpace(b.String()), "\n", " | "))
	go func() {
		for {
			if data, err := os.ReadFile(s.confirmPath); err == nil {
				_ = os.Remove(s.confirmPath)
				if strings.TrimSpace(string(data)) == "match" {
					if err := s.vh.ConfirmSAS(ctx, txn); err != nil {
						s.done <- fmt.Errorf("confirm: %w", err)
					}
				} else {
					_ = s.vh.CancelVerification(ctx, txn, event.VerificationCancelCodeSASMismatch, "emojis did not match")
					s.done <- errors.New("owner said the emojis did not match")
				}
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
}

func (s *sasFlow) VerificationCancelled(ctx context.Context, txn id.VerificationTransactionID, code event.VerificationCancelCode, reason string) {
	s.done <- fmt.Errorf("verification cancelled: %s (%s)", reason, code)
}

func (s *sasFlow) VerificationDone(ctx context.Context, txn id.VerificationTransactionID, method event.VerificationMethod) {
	s.done <- nil
}

// VerifyDevice runs emoji verification and imports the key backup from a trusted device.
func (m *Matrix) VerifyDevice(ctx context.Context) error {
	log := m.log
	// Don't advance the service's saved sync position, and skip room data:
	// verification only needs to-device events.
	m.cli.Store = mautrix.NewMemorySyncStore()
	m.cli.Syncer.(*mautrix.DefaultSyncer).FilterJSON = &mautrix.Filter{
		Presence:    &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
		AccountData: &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
		Room:        &mautrix.RoomFilter{Rooms: []id.RoomID{"!none:invalid"}},
	}
	flow := &sasFlow{emojiPath: filepath.Join(m.stateDir, "sas-emojis.txt"), confirmPath: filepath.Join(m.stateDir, "sas-confirm"),
		done: make(chan error, 4), log: log}
	_ = os.Remove(flow.emojiPath)
	_ = os.Remove(flow.confirmPath)
	flow.vh = verificationhelper.NewVerificationHelper(m.cli, m.mach, verificationhelper.NewInMemoryVerificationStore(), flow, false, false, true)
	if err := flow.vh.Init(ctx); err != nil {
		return err
	}
	syncCtx, stopSync := context.WithCancel(ctx)
	defer stopSync()
	go func() {
		for syncCtx.Err() == nil {
			if err := m.cli.SyncWithContext(syncCtx); err != nil && syncCtx.Err() == nil {
				log.Warn().Err(err).Msg("sync error")
				time.Sleep(5 * time.Second)
			}
		}
	}()
	select {
	case <-m.synced:
	case <-time.After(60 * time.Second):
		return errors.New("initial sync timed out")
	}
	var err error
	if flow.ours, err = flow.vh.StartVerification(ctx, m.cli.UserID); err != nil {
		return fmt.Errorf("send verification request: %w", err)
	}
	log.Info().Msg("verification request sent to the owner's other Beeper devices")
	select {
	case err = <-flow.done:
		if err != nil {
			return err
		}
	case <-time.After(15 * time.Minute):
		return errors.New("verification timed out")
	}
	_ = os.Remove(flow.emojiPath)
	log.Info().Msg("device verified; requesting key backup secret")

	var bk *backup.MegolmBackupKey
	err = m.mach.GetOrRequestSecret(ctx, id.SecretMegolmBackupV1, func(secret string) (bool, error) {
		raw, derr := decodeSecret(secret)
		if derr != nil {
			return false, nil
		}
		k, derr := backup.MegolmBackupKeyFromBytes(raw)
		if derr != nil {
			return false, nil
		}
		if _, derr = m.mach.GetAndVerifyLatestKeyBackupVersion(ctx, k); derr != nil {
			return false, nil
		}
		bk = k
		return true, os.WriteFile(m.backupKeyPath(), raw, 0o600)
	}, 90*time.Second)
	if err != nil || bk == nil {
		fmt.Println("device verified; key backup secret not received (new messages will still decrypt; older history may not)")
		return nil
	}
	version, err := m.mach.DownloadAndStoreLatestKeyBackup(ctx, bk)
	if err != nil {
		return fmt.Errorf("key backup download: %w", err)
	}
	fmt.Printf("device verified; key backup %s imported\n", version)
	return nil
}

func decodeSecret(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, nil
	}
	return base64.StdEncoding.DecodeString(s)
}
