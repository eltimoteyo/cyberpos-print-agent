package agent

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Abrir el cajón de dinero SIN imprimir nada.
//
// Una bodega que cobra sin ticket («Solo si me lo piden») necesita igual el
// cajón para dar el vuelto. El cajón cuelga del conector RJ11 de la ticketera
// y se abre con un pulso que manda la propia impresora (ESC p): basta con
// enviarle esa orden sola, sin texto, sin avance de papel y sin corte.
//
// Llega por dos vías, como los tickets:
//   - del gateway por WebSocket: trabajo con target_format "drawer";
//   - de la aplicación por HTTP local: POST /drawer/open.
//
// Un mismo trabajo NUNCA abre el cajón dos veces (reintentos, reenvíos al
// reconectar): abrirlo cuando nadie está cobrando es un riesgo, no un detalle.

// rawSender: por donde salen los bytes hacia la impresora. Las pruebas lo
// sustituyen para ver exactamente qué órdenes recibe.
var rawSender = sendRawToPrinter

// buildDrawerBytes: inicializar la impresora y el pulso del cajón; nada más.
func buildDrawerBytes() []byte {
	return append(escposInit(), escposOpenDrawer()...)
}

func sendDrawerOpen(printerName string) error {
	printerName = strings.TrimSpace(printerName)
	if printerName == "" {
		return errors.New("printerName is required")
	}
	return rawSender(printerName, buildDrawerBytes())
}

// openDrawerOnce abre el cajón para un trabajo y anota el resultado. Si el
// trabajo ya se hizo, devuelve lo anotado sin volver a abrir.
func (s *Server) openDrawerOnce(jobID, printerName string) (status, errMsg string, duplicate bool) {
	jobID = strings.TrimSpace(jobID)
	if jobID != "" {
		s.mu.Lock()
		if done, found := s.processed[jobID]; found {
			s.mu.Unlock()
			return done.Status, done.Error, true
		}
		if _, busy := s.processing[jobID]; busy {
			s.mu.Unlock()
			return "processing", "", true
		}
		s.processing[jobID] = struct{}{}
		s.mu.Unlock()
	}

	status = "printed"
	if err := sendDrawerOpen(printerName); err != nil {
		status, errMsg = "failed", err.Error()
	}

	now := time.Now().UTC().Format(time.RFC3339)
	s.mu.Lock()
	if jobID != "" {
		delete(s.processing, jobID)
		s.processed[jobID] = processedPrintJob{Status: status, PrinterName: printerName, Error: errMsg, UpdatedAt: now}
		s.trimProcessedLocked()
	}
	s.stat.LastJobID = jobID
	s.stat.LastPrinterName = printerName
	s.stat.LastUpdatedAt = now
	if status == "printed" {
		s.stat.LastPrintStatus = "drawer_opened"
		s.stat.LastError = ""
	} else {
		s.stat.LastPrintStatus = "failed"
		s.stat.LastError = errMsg
		s.stat.FailedPrints++
	}
	s.mu.Unlock()

	logStructured("info", "drawer_open", map[string]any{"job_id": jobID, "printer": printerName, "status": status, "error": errMsg})
	return status, errMsg, false
}

func (s *Server) defaultPrinterName() string {
	if cfg, ok, err := s.store.Load(); err == nil && ok {
		return strings.TrimSpace(cfg.PrinterName)
	}
	return ""
}

func drawerResult(jobID, printerName, status, errMsg string) WSJobResultPayload {
	result := WSJobResultPayload{
		JobID:        jobID,
		Status:       status,
		ErrorMessage: errMsg,
		Result:       map[string]any{"printerName": printerName, "drawer": true},
	}
	if status == "printed" {
		ts := time.Now().Unix()
		result.PrintedAt = &ts
	}
	return result
}

// RunDrawerJob atiende la orden de abrir el cajón que llega del gateway.
func (s *Server) RunDrawerJob(jobID, printerName string) {
	if strings.TrimSpace(printerName) == "" {
		printerName = s.defaultPrinterName()
	}
	status, errMsg, _ := s.openDrawerOnce(jobID, printerName)
	if status == "processing" {
		return // el que lo está abriendo ya informará
	}
	s.reportJobResult(jobID, drawerResult(jobID, printerName, status, errMsg))
}

type openDrawerRequest struct {
	JobID       string `json:"jobId"`
	PrinterName string `json:"printerName"`
	APIBaseURL  string `json:"apiBaseUrl"`
	BearerToken string `json:"bearerToken"`
}

// handleOpenDrawer: POST /drawer/open, la vía local (la aplicación en la misma
// computadora). Responde cuando el pulso ya salió hacia la impresora.
func (s *Server) handleOpenDrawer(w http.ResponseWriter, r *http.Request) {
	if !s.requirePairingToken(w, r) {
		return
	}
	if !s.requireSignedRequest(w, r) {
		return
	}
	var payload openDrawerRequest
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	printerName := strings.TrimSpace(payload.PrinterName)
	if printerName == "" {
		printerName = s.defaultPrinterName()
	}
	if printerName == "" {
		writeError(w, http.StatusBadRequest, "printerName is required when local config is missing")
		return
	}

	status, errMsg, duplicate := s.openDrawerOnce(payload.JobID, printerName)
	if !duplicate {
		result := drawerResult(strings.TrimSpace(payload.JobID), printerName, status, errMsg)
		s.reportJobResult(result.JobID, result)
		if err := reportPrintJobResult(payload.APIBaseURL, payload.BearerToken, result.JobID, status, result.Result); err != nil {
			logStructured("warn", "print_job_report_failed", map[string]any{"job_id": result.JobID, "error": err.Error()})
		}
	}
	if status == "failed" {
		writeError(w, http.StatusInternalServerError, "drawer open failed: "+errMsg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message": "drawer opened", "jobId": payload.JobID, "printerName": printerName,
		"status": status, "duplicate": duplicate,
	})
}
