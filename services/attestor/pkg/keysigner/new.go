package keysigner

import (
	"encoding/hex"
	"fmt"
	"os"

	"github.com/diadata.org/Spectra-interoperability/services/attestor/pkg/config"
)

// New constructs the primary (intent) KeySigner from configuration,
// branching on cfg.Attestor.SigningBackend.
func New(cfg *config.Config) (KeySigner, error) {
	primary := config.SignerConfig{
		SigningBackend: cfg.Attestor.SigningBackend,
		PrivateKey:     cfg.Attestor.PrivateKey,
		PKCS11:         cfg.Attestor.PKCS11,
	}
	return newFromSignerConfig(primary, config.PKCS11PINEnvVar)
}

// NewTxSigner constructs the tx (relayer) KeySigner from
// cfg.Attestor.TxSigner. When TxSigner.SigningBackend is unset, it falls
// back to the primary signer returned by New(cfg) — today's behavior of
// signing and sending transactions with the same key, kept for backward
// compatibility with deployments that don't configure tx_signer.
func NewTxSigner(cfg *config.Config) (KeySigner, error) {
	if cfg.Attestor.TxSigner.SigningBackend == "" {
		return New(cfg)
	}
	return newFromSignerConfig(cfg.Attestor.TxSigner, config.TxSignerPKCS11PINEnvVar)
}

// newFromSignerConfig constructs a KeySigner from a SignerConfig, reading
// the PKCS#11 PIN (if applicable) from pinEnvVar.
func newFromSignerConfig(signer config.SignerConfig, pinEnvVar string) (KeySigner, error) {
	switch signer.SigningBackend {
	case config.SigningBackendPKCS11:
		return newPKCS11KeySignerFromConfig(signer.PKCS11, pinEnvVar)
	case config.SigningBackendPrivateKey, "":
		return NewHexKeySigner(signer.PrivateKey)
	default:
		return nil, fmt.Errorf("unsupported signing backend: %s", signer.SigningBackend)
	}
}

// newPKCS11KeySignerFromConfig constructs a PKCS11KeySigner (shared module
// implementation) from a PKCS11Config, reading the token PIN from pinEnvVar
// (kept for deployment compatibility; the shared module's PKCS11_PIN
// convention is not used here so config validation stays the single source
// of truth).
func newPKCS11KeySignerFromConfig(p11cfg config.PKCS11Config, pinEnvVar string) (*PKCS11KeySigner, error) {
	pin := os.Getenv(pinEnvVar)
	if pin == "" {
		return nil, fmt.Errorf("pkcs11: %s environment variable is required", pinEnvVar)
	}

	var keyID []byte
	if p11cfg.KeyID != "" {
		var err error
		keyID, err = hex.DecodeString(p11cfg.KeyID)
		if err != nil {
			return nil, fmt.Errorf("pkcs11: failed to decode key_id as hex: %w", err)
		}
	}

	return NewPKCS11KeySigner(PKCS11Params{
		ModulePath:     p11cfg.ModulePath,
		TokenLabel:     p11cfg.TokenLabel,
		SlotNumber:     p11cfg.SlotNumber,
		Pin:            pin,
		KeyLabel:       p11cfg.KeyLabel,
		PublicKeyLabel: p11cfg.PublicKeyLabel,
		KeyID:          keyID,
	})
}
