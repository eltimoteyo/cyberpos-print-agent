package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

type PrinterInfo struct {
	Name        string `json:"name"`
	Default     bool   `json:"default"`
	WorkOffline bool   `json:"workOffline"`
	PortName    string `json:"portName"`
	DriverName  string `json:"driverName"`
}

// virtualPrinterPorts identifies Windows port types that don't map to physical hardware.
// Sending raw ESC/POS bytes to these ports would fail or open an interactive save dialog.
var virtualPrinterPorts = map[string]bool{
	"portprompt:": true, // "Save As" dialog — Microsoft Print to PDF, XPS
	"shrfax:":     true, // Windows Fax
	"nul:":        true, // NUL device
}

// virtualPrinterKeywords identifies common software/virtual printers by name fragment.
var virtualPrinterKeywords = []string{
	"microsoft print to pdf",
	"microsoft xps document writer",
	"onenote",
	"fax",
	"pdf24",
	"adobe pdf",
	"cutepdf",
	"dopdf",
	"foxit",
	"bullzip",
	"pdfcreator",
	"print to pdf",
	"xps document writer",
}

// isVirtualPrinter returns true for printers that don't accept raw ESC/POS bytes
// or require interactive user input (e.g. a "Save As" dialog).
func isVirtualPrinter(p PrinterInfo) bool {
	if virtualPrinterPorts[strings.ToLower(strings.TrimSpace(p.PortName))] {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(p.Name))
	for _, kw := range virtualPrinterKeywords {
		if strings.Contains(name, kw) {
			return true
		}
	}
	return false
}

func listPrinters() ([]PrinterInfo, error) {
	if runtime.GOOS != "windows" {
		return []PrinterInfo{}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	command := "Get-CimInstance Win32_Printer | Select-Object Name,Default,WorkOffline,PortName,DriverName | ConvertTo-Json -Compress"
	out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", command).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("powershell printer query failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" || trimmed == "null" {
		return []PrinterInfo{}, nil
	}

	var all []PrinterInfo
	if err := json.Unmarshal([]byte(trimmed), &all); err != nil {
		var one PrinterInfo
		if err := json.Unmarshal([]byte(trimmed), &one); err != nil {
			return nil, fmt.Errorf("invalid printer JSON response")
		}
		all = []PrinterInfo{one}
	}

	real := all[:0]
	for _, p := range all {
		if !isVirtualPrinter(p) {
			real = append(real, p)
		}
	}
	return real, nil
}

// tcpAddressForPrinter looks up the printer's Windows port name and returns
// an IP:port string if the port is a network TCP/IP port, or "" otherwise.
// Recognized formats: "IP_192.168.1.250", "192.168.1.250", "192.168.1.250:9100".
func tcpAddressForPrinter(printerName string) string {
	printers, err := listPrinters()
	if err != nil {
		return ""
	}
	for _, p := range printers {
		if !strings.EqualFold(p.Name, printerName) {
			continue
		}
		port := strings.TrimSpace(p.PortName)
		// "IP_x.x.x.x" — standard Windows TCP/IP port
		if strings.HasPrefix(port, "IP_") {
			return net.JoinHostPort(port[3:], "9100")
		}
		// Already "x.x.x.x" or "x.x.x.x:port"
		host, rawPort, err := net.SplitHostPort(port)
		if err != nil {
			// No port part — try bare IP
			if net.ParseIP(port) != nil {
				return net.JoinHostPort(port, "9100")
			}
			return ""
		}
		if _, err := strconv.Atoi(rawPort); err != nil {
			return ""
		}
		return net.JoinHostPort(host, rawPort)
	}
	return ""
}

// writeRawViaTCP sends raw bytes to a printer via a direct TCP socket (port 9100).
// This bypasses the Windows print spooler and works with any ESC/POS network printer.
func writeRawViaTCP(address string, data []byte) error {
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		return fmt.Errorf("TCP connect to %s failed: %w", address, err)
	}
	defer conn.Close()
	conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	n, err := conn.Write(data)
	if err != nil {
		return fmt.Errorf("TCP write failed: %w", err)
	}
	if n != len(data) {
		return fmt.Errorf("TCP write incomplete: %d/%d bytes", n, len(data))
	}
	return nil
}

// dispatchRaw sends raw ESC/POS bytes to the named printer.
// It automatically uses TCP/IP for network printers and the Windows spooler for USB.
func dispatchRaw(printerName string, data []byte) error {
	if addr := tcpAddressForPrinter(printerName); addr != "" {
		return writeRawViaTCP(addr, data)
	}
	return writeRawToPrinter(printerName, data)
}

func sendTestPrint(printerName string) error {
	if runtime.GOOS != "windows" {
		return errors.New("test print is currently supported only on Windows")
	}

	printerName = strings.TrimSpace(printerName)
	if printerName == "" {
		return errors.New("printerName is required")
	}

	content := strings.Join([]string{
		"==============================",
		"CyberERP - Test Print",
		"If you can read this, agent connectivity is OK.",
		time.Now().Format(time.RFC3339),
		"==============================",
	}, "\r\n") + "\r\n\r\n"

	data := escposInit()
	data = append(data, []byte(content)...)
	data = append(data, escposCutPartial()...)

	return dispatchRaw(printerName, data)
}

func sendTicketPrint(printerName, title string, lines, footer []string, openDrawer, cutPaper bool, qr string, logo *TicketLogo, paperWidth string) error {
	if runtime.GOOS != "windows" {
		return errors.New("ticket print is currently supported only on Windows")
	}

	printerName = strings.TrimSpace(printerName)
	if printerName == "" {
		return errors.New("printerName is required")
	}

	return rawSender(printerName, buildTicketBytes(title, lines, footer, openDrawer, cutPaper, qr, logo, paperWidth, printableDots(printerName)))
}

// sendRawToPrinter entrega bytes ESC/POS tal cual (cola RAW de Windows o TCP).
func sendRawToPrinter(printerName string, data []byte) error {
	return dispatchRaw(printerName, data)
}

// printableDots pregunta al driver de Windows cuántos puntos imprime la
// impresora a lo ancho (GetDeviceCaps HORZRES y LOGPIXELSX). Con eso el ticket
// se centra en el papel (escposPrintArea). Si el driver no responde o no
// parece una térmica de rollo, 0: el ticket sale como siempre.
func printableDots(printerName string) int {
	name, err := syscall.UTF16PtrFromString(printerName)
	if err != nil {
		return 0
	}
	driver, _ := syscall.UTF16PtrFromString("WINSPOOL")
	gdi := syscall.NewLazyDLL("gdi32.dll")
	createDC := gdi.NewProc("CreateDCW")
	deleteDC := gdi.NewProc("DeleteDC")
	getDeviceCaps := gdi.NewProc("GetDeviceCaps")
	if createDC.Find() != nil || deleteDC.Find() != nil || getDeviceCaps.Find() != nil {
		return 0
	}
	hdc, _, _ := createDC.Call(uintptr(unsafe.Pointer(driver)), uintptr(unsafe.Pointer(name)), 0, 0)
	if hdc == 0 {
		return 0
	}
	defer deleteDC.Call(hdc)
	const horzRes, logPixelsX = 8, 88
	dots, _, _ := getDeviceCaps.Call(hdc, horzRes)
	dpi, _, _ := getDeviceCaps.Call(hdc, logPixelsX)
	return thermalPrintableDots(int(int32(dots)), int(int32(dpi)))
}

type docInfo1 struct {
	pDocName    *uint16
	pOutputFile *uint16
	pDatatype   *uint16
}

func writeRawToPrinter(printerName string, data []byte) error {
	if len(data) == 0 {
		return errors.New("empty print payload")
	}

	printerNamePtr, err := syscall.UTF16PtrFromString(printerName)
	if err != nil {
		return fmt.Errorf("invalid printer name: %w", err)
	}

	dll := syscall.NewLazyDLL("winspool.drv")
	openPrinter := dll.NewProc("OpenPrinterW")
	closePrinter := dll.NewProc("ClosePrinter")
	startDocPrinter := dll.NewProc("StartDocPrinterW")
	endDocPrinter := dll.NewProc("EndDocPrinter")
	startPagePrinter := dll.NewProc("StartPagePrinter")
	endPagePrinter := dll.NewProc("EndPagePrinter")
	writePrinter := dll.NewProc("WritePrinter")

	var handle uintptr
	r1, _, err := openPrinter.Call(uintptr(unsafe.Pointer(printerNamePtr)), uintptr(unsafe.Pointer(&handle)), 0)
	if r1 == 0 {
		return fmt.Errorf("OpenPrinterW failed: %w", err)
	}
	defer closePrinter.Call(handle)

	docName, _ := syscall.UTF16PtrFromString("CyberERP Ticket")
	rawType, _ := syscall.UTF16PtrFromString("RAW")
	docInfo := docInfo1{
		pDocName:  docName,
		pDatatype: rawType,
	}

	r1, _, err = startDocPrinter.Call(handle, 1, uintptr(unsafe.Pointer(&docInfo)))
	if r1 == 0 {
		return fmt.Errorf("StartDocPrinterW failed: %w", err)
	}
	defer endDocPrinter.Call(handle)

	r1, _, err = startPagePrinter.Call(handle)
	if r1 == 0 {
		return fmt.Errorf("StartPagePrinter failed: %w", err)
	}
	defer endPagePrinter.Call(handle)

	var written uint32
	r1, _, err = writePrinter.Call(
		handle,
		uintptr(unsafe.Pointer(&data[0])),
		uintptr(uint32(len(data))),
		uintptr(unsafe.Pointer(&written)),
	)
	if r1 == 0 {
		return fmt.Errorf("WritePrinter failed: %w", err)
	}
	if written != uint32(len(data)) {
		return fmt.Errorf("WritePrinter wrote %d/%d bytes", written, len(data))
	}

	return nil
}
