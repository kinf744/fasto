// ================================================================
// sshws.go — TCP RAW Injector + WebSocket → SSH (OPTIMISÉ)
// Go 1.13+ | systemd OK
// Auteur : @kighmu (optimisé & stabilisé)
// Licence : MIT
// ================================================================

package main

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// =====================
// Constantes
// =====================
const (
	wsGUID      = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	infoFile    = ".kighmu_info"
	binPath     = "/usr/local/bin/sshws"
	servicePath = "/etc/systemd/system/sshws.service"

	logDir  = "/var/log/sshws"
	logFile = "/var/log/sshws/sshws.log"

	// Sniffing de la première requête : on lit JUSQU'À la fin du bloc
	// d'en-têtes HTTP (\r\n\r\n ou \n\n) au lieu d'un seul Read().
	// L'ancien Read unique (4096 o) cassait les payloads fragmentés
	// ([split]/[delay] des clients : la ligne « Upgrade: websocket »
	// arrivait après le premier paquet → mauvaise classification
	// 200 au lieu de 101, en-têtes restants balancés tels quels sur
	// SSH), perdait les octets pipelinés après les en-têtes dans le
	// même paquet, et ne tolérait aucun préfixe parasite avant la
	// requête (token en première ligne vu dans les logs clients
	// juste avant la ligne de statut).
	sniffTimeout = 8 * time.Second
	sniffMax     = 16 * 1024
)

// =====================
// Utils
// =====================
func writeFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
	return err
}

func acceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func tuneTCP(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
		tc.SetKeepAlive(true)
		tc.SetKeepAlivePeriod(20 * time.Second)
		tc.SetReadBuffer(4 * 1024 * 1024)
		tc.SetWriteBuffer(4 * 1024 * 1024)
	}
}

func fastPipe(dst, src net.Conn) {
	buf := make([]byte, 64*1024) // buffer optimal
	io.CopyBuffer(dst, src, buf)
	dst.Close()
	src.Close()
}

// =====================
// Logging
// =====================
func setupLogging() {
	_ = os.MkdirAll(logDir, 0755)
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		log.Fatal(err)
	}
	log.SetOutput(io.MultiWriter(os.Stdout, f))
	log.SetFlags(log.LstdFlags)
}

// =====================
// systemd
// =====================
func ensureSystemd(listen, host, port string) {
	if _, err := os.Stat(servicePath); err == nil {
		return
	}

	unit := fmt.Sprintf(`[Unit]
Description=SSHWS WS + TCP RAW Tunnel
After=network.target
Wants=network.target

[Service]
Type=simple
User=root
ExecStart=%s -listen %s -target-host %s -target-port %s
Restart=always
RestartSec=0
LimitNOFILE=1048576
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
`, binPath, listen, host, port)

	_ = writeFile(servicePath, []byte(unit), 0644)
	exec.Command("systemctl", "daemon-reload").Run()
	exec.Command("systemctl", "enable", "sshws").Run()
	exec.Command("systemctl", "restart", "sshws").Run()
}

// =====================
// Sniffing première requête
// =====================

var httpMethods = []string{"GET ", "POST ", "CONNECT ", "PUT ", "DELETE ", "HEAD ", "OPTIONS ", "PATCH "}

// methodOffset cherche le début d'une requête HTTP (méthode) dans b.
// Retourne -1 si aucun. Tolère un préfixe parasite (ex. ligne token)
// avant la requête : la méthode peut commencer après un '\n'.
func methodOffset(b []byte) int {
	s := strings.ToUpper(string(b))
	for _, m := range httpMethods {
		if strings.HasPrefix(s, m) {
			return 0
		}
	}
	best := -1
	for _, m := range httpMethods {
		if i := strings.Index(s, "\n"+m); i >= 0 && (best < 0 || i+1 < best) {
			best = i + 1
		}
	}
	return best
}

// headerEnd retourne l'index juste après le terminateur d'en-têtes
// (\r\n\r\n ou \n\n), ou -1 si le bloc n'est pas encore complet.
func headerEnd(b []byte) int {
	if i := bytes.Index(b, []byte("\r\n\r\n")); i >= 0 {
		return i + 4
	}
	if i := bytes.Index(b, []byte("\n\n")); i >= 0 {
		return i + 2
	}
	return -1
}

// readFirstBlock lit jusqu'à la fin du bloc d'en-têtes HTTP (ou
// timeout / EOF / plafond), EN CONSERVANT les octets éventuellement
// déjà présents après les en-têtes (pipelinés) : l'appelant les
// retransmettra à la cible. Un préfixe "SSH-" (client SSH direct)
// stoppe la lecture immédiatement.
func readFirstBlock(c net.Conn) []byte {
	_ = c.SetReadDeadline(time.Now().Add(sniffTimeout))
	defer c.SetReadDeadline(time.Time{})
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 1024)
	for len(buf) < sniffMax {
		n, err := c.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if headerEnd(buf) >= 0 || bytes.HasPrefix(buf, []byte("SSH-")) {
				break
			}
		}
		if err != nil {
			break
		}
	}
	return buf
}

func wsKey(header []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(header))
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(strings.ToLower(line), "sec-websocket-key:") {
			return strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
		}
	}
	return "dGhlIHNhbXBsZSBub25jZQ=="
}

// =====================
// Connexion client entrante
// =====================
func handleConn(c net.Conn, target string) {
	tuneTCP(c)

	first := readFirstBlock(c)
	if len(first) == 0 {
		c.Close()
		return
	}

	end := headerEnd(first)
	// Recherche de la méthode limitée au bloc d'en-têtes si présent,
	// sinon sur tout le buffer lu.
	search := first
	if end >= 0 {
		search = first[:end]
	}
	start := methodOffset(search)

	var header, leftover []byte
	isSSH := bytes.HasPrefix(bytes.TrimLeft(first, "\r\n"), []byte("SSH-"))
	if end >= 0 && start >= 0 {
		header = first[start:end]
		leftover = first[end:]
		if start > 0 {
			log.Printf("[WS] préfixe parasite ignoré (%d octets avant la requête)", start)
		}
	} else {
		// Pas d'en-têtes HTTP complets : tout est retransmis tel quel
		// (client SSH direct, ou requête sans ligne vide finale).
		leftover = first
	}

	isWS := header != nil && strings.Contains(strings.ToLower(string(header)), "upgrade: websocket")

	r, err := net.Dial("tcp", target)
	if err != nil {
		c.Close()
		return
	}
	tuneTCP(r)

	switch {
	case isWS:
		log.Println("[WS]", c.RemoteAddr())
		resp := "HTTP/1.1 101 KIGHMU_KIAJE\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + acceptKey(wsKey(header)) + "\r\n\r\n"
		c.Write([]byte(resp))
	case isSSH:
		// Client SSH direct : aucun en-tête HTTP, pipe pur.
		log.Println("[TCP-SSH]", c.RemoteAddr())
	default:
		log.Println("[TCP]", c.RemoteAddr())
		c.Write([]byte("HTTP/1.1 200 OK KIGHMU_KIAJE\r\n\r\n"))
	}

	// Octets déjà lus après les en-têtes (pipelinés) : ne pas les perdre.
	if len(leftover) > 0 {
		r.Write(leftover)
	}

	go fastPipe(r, c)
	go fastPipe(c, r)
}

// =====================
// MAIN
// =====================
func main() {
	runtime.GOMAXPROCS(runtime.NumCPU())

	listen := flag.String("listen", "80", "Listen port")
	targetHost := flag.String("target-host", "127.0.0.1", "SSH host")
	targetPort := flag.String("target-port", "22", "SSH port")
	flag.Parse()

	setupLogging()
	ensureSystemd(*listen, *targetHost, *targetPort)

	target := net.JoinHostPort(*targetHost, *targetPort)

	ln, err := net.Listen("tcp", ":"+*listen)
	if err != nil {
		log.Fatal(err)
	}

	log.Println("🚀 SSHWS WS + TCP RAW OPTIMISÉ actif sur :", *listen)

	for {
		client, err := ln.Accept()
		if err != nil {
			continue
		}
		go handleConn(client, target)
	}
}
