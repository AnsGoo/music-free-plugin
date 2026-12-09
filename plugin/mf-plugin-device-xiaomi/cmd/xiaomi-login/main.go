// xiaomi-login is a standalone helper that logs into a Xiaomi account via
// QR code and prints the four credentials the MusicFree device plugin needs:
// serviceToken, userId, passToken and deviceId. It never handles or stores the
// account password.
//
// Usage:
//
//	xiaomi-login                 # QR login, print credentials
//	xiaomi-login --out FILE      # also save credentials to FILE (0600)
//	xiaomi-login --renew FILE    # renew serviceToken from saved passToken
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"musicfree-plugin-device-xiaomi/internal/xiaomiauth"
)

func main() {
	out := flag.String("out", "", "save credentials JSON to this file (mode 0600)")
	renew := flag.String("renew", "", "renew serviceToken from a saved credentials file")
	timeout := flag.Duration("timeout", 5*time.Minute, "QR login / renewal timeout")
	noOpen := flag.Bool("no-open", false, "do not try to open the QR page in a browser")
	flag.Parse()

	if err := run(*out, *renew, *timeout, *noOpen); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(outPath, renewPath string, timeout time.Duration, noOpen bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var creds xiaomiauth.Credentials
	if renewPath != "" {
		loaded, err := loadCredentials(renewPath)
		if err != nil {
			return err
		}
		fmt.Println("Renewing serviceToken with saved passToken/deviceId ...")
		token, err := xiaomiauth.RefreshServiceToken(ctx, nil, loaded.DeviceID, loaded.UserID, loaded.PassToken, loaded.SSecurity)
		if err != nil {
			return fmt.Errorf("renew failed (passToken may be expired, run a fresh QR login): %w", err)
		}
		loaded.ServiceToken = token
		creds = loaded
	} else {
		fmt.Println("Xiaomi QR login")
		fmt.Println("Open the QR page on your PHONE with the Mi Home app and confirm the login.")
		var err error
		creds, err = xiaomiauth.Login(ctx, nil, func(qr xiaomiauth.QRLogin) {
			fmt.Println()
			fmt.Println("QR image :", qr.QR)
			fmt.Println("Login page:", qr.LoginURL)
			fmt.Println()
			if !noOpen {
				openBrowser(qr.LoginURL)
			}
			fmt.Printf("Waiting for scan (timeout %s) ...\n", timeout)
		})
		if err != nil {
			return err
		}
	}

	if outPath != "" {
		if err := saveCredentials(outPath, creds); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Saved to", outPath)
	}
	printCredentials(creds)
	return nil
}

func printCredentials(c xiaomiauth.Credentials) {
	fmt.Println()
	fmt.Println("=== Copy these into MusicFree: 设备插件 → 配置 → 密钥 ===")
	fmt.Println("serviceToken:", c.ServiceToken)
	fmt.Println("userId      :", c.UserID)
	fmt.Println("passToken   :", c.PassToken)
	fmt.Println("deviceId    :", c.DeviceID)
	fmt.Println("ssecurity   :", c.SSecurity)
	fmt.Println()
	fmt.Println("Keep passToken + deviceId + ssecurity safe: together they allow silent token")
	fmt.Println("renewal without your password. All three must be saved as plugin secrets.")
}

func saveCredentials(path string, c xiaomiauth.Credentials) error {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func loadCredentials(path string) (xiaomiauth.Credentials, error) {
	var c xiaomiauth.Credentials
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("invalid credentials file: %w", err)
	}
	if c.PassToken == "" || c.DeviceID == "" {
		return c, fmt.Errorf("credentials file missing passToken/deviceId")
	}
	return c, nil
}

// openBrowser is best-effort: the QR URL is always printed as a fallback.
func openBrowser(target string) {
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		return
	}
	var cmd string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		cmd, args = "open", []string{target}
	case "windows":
		cmd, args = "rundll32", []string{"url.dll,FileProtocolHandler", target}
	default:
		cmd, args = "xdg-open", []string{target}
	}
	if _, err := exec.LookPath(cmd); err != nil {
		return
	}
	_ = exec.Command(cmd, args...).Start()
}
