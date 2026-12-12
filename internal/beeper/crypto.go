package beeper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
)

func (m *Matrix) decrypt(ctx context.Context, evt *event.Event) (*event.Event, error) {
	_ = evt.Content.ParseRaw(evt.Type)
	dec, err := m.helper.Decrypt(ctx, evt)
	if !errors.Is(err, cryptohelper.NoSessionFound) && !errors.Is(err, crypto.ErrNoSessionFound) {
		return dec, err
	}
	if m.backupKey == nil || m.backupVersion == "" {
		return nil, cryptohelper.NoSessionFound
	}
	c := evt.Content.AsEncrypted()
	resp, berr := m.cli.GetKeyBackupForRoomAndSession(ctx, m.backupVersion, evt.RoomID, c.SessionID)
	if berr != nil {
		return nil, cryptohelper.NoSessionFound
	}
	data, berr := resp.SessionData.Decrypt(m.backupKey)
	if berr != nil {
		return nil, cryptohelper.NoSessionFound
	}
	if _, berr = m.mach.ImportRoomKeyFromBackup(ctx, m.backupVersion, evt.RoomID, c.SessionID, data); berr != nil {
		return nil, cryptohelper.NoSessionFound
	}
	return m.helper.Decrypt(ctx, evt)
}

func (m *Matrix) backupKeyPath() string { return filepath.Join(m.stateDir, "megolm-backup-key") }

func (m *Matrix) loadBackupKey(ctx context.Context) {
	b, err := os.ReadFile(m.backupKeyPath())
	if err != nil {
		return
	}
	key, err := backup.MegolmBackupKeyFromBytes(b)
	if err != nil {
		return
	}
	info, err := m.mach.GetAndVerifyLatestKeyBackupVersion(ctx, key)
	if err != nil || info == nil {
		m.log.Warn().Err(err).Msg("key backup unavailable")
		return
	}
	m.backupKey, m.backupVersion = key, info.Version
}

// Verify cross-signs this device with the owner's recovery key and imports
// the server-side key backup so existing history can be decrypted.
func (m *Matrix) Verify(ctx context.Context, recoveryKey string) (int, error) {
	if err := m.mach.VerifyWithRecoveryKey(ctx, recoveryKey); err != nil {
		return 0, fmt.Errorf("recovery key verification failed: %w", err)
	}
	keyID, keyData, err := m.mach.SSSS.GetDefaultKeyData(ctx)
	if err != nil {
		return 0, err
	}
	key, err := keyData.VerifyRecoveryKey(keyID, recoveryKey)
	if err != nil {
		return 0, err
	}
	raw, err := m.mach.SSSS.GetDecryptedAccountData(ctx, event.AccountDataMegolmBackupKey, key)
	if err != nil {
		return 0, fmt.Errorf("no key backup secret: %w", err)
	}
	bk, err := backup.MegolmBackupKeyFromBytes(raw)
	if err != nil {
		return 0, err
	}
	if err = os.WriteFile(m.backupKeyPath(), raw, 0o600); err != nil {
		return 0, err
	}
	version, err := m.mach.DownloadAndStoreLatestKeyBackup(ctx, bk)
	if err != nil {
		return 0, fmt.Errorf("key backup download: %w", err)
	}
	m.backupKey, m.backupVersion = bk, version
	info, err := m.cli.GetKeyBackupLatestVersion(ctx)
	if err != nil {
		return 0, nil
	}
	return info.Count, nil
}
