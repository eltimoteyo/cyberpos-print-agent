package agent

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// El pulso del cajón por el pin 2 del conector (ESC p 0), 50 ms encendido y
// 500 ms apagado: la orden estándar de las ticketeras compatibles con Epson.
var drawerPulse = []byte{0x1b, 0x70, 0x00, 0x19, 0xfa}

type sentRaw struct {
	printer string
	data    []byte
}

// captureRaw sustituye la salida a la impresora y anota lo que recibe.
func captureRaw(t *testing.T) func() []sentRaw {
	t.Helper()
	var mu sync.Mutex
	var sent []sentRaw
	previous := rawSender
	rawSender = func(printerName string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, sentRaw{printer: printerName, data: append([]byte(nil), data...)})
		return nil
	}
	t.Cleanup(func() { rawSender = previous })
	return func() []sentRaw {
		mu.Lock()
		defer mu.Unlock()
		return append([]sentRaw(nil), sent...)
	}
}

func newDrawerTestServer(t *testing.T) *Server {
	t.Helper()
	srv, err := NewServer(ServerConfig{DataDir: t.TempDir(), Version: "test"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv
}

func TestBuildDrawerBytesSoloAbreElCajon(t *testing.T) {
	got := buildDrawerBytes()
	want := append(escposInit(), drawerPulse...)
	if !bytes.Equal(got, want) {
		t.Fatalf("bytes del cajón = % x, se esperaba % x", got, want)
	}
	// Ni avance de papel (ESC d) ni corte (GS V): no se gasta papel.
	if bytes.Contains(got, []byte{0x1b, 0x64}) || bytes.Contains(got, []byte{0x1d, 0x56}) {
		t.Fatalf("abrir el cajón no debe avanzar ni cortar papel: % x", got)
	}
}

func TestTicketConCajonLlevaElPulsoAntesDelCorte(t *testing.T) {
	with := buildTicketBytes("NOTA DE VENTA NV01-1", []string{"Pan x 5"}, nil, true, true, "", nil, "80mm", 0)
	at := bytes.Index(with, drawerPulse)
	cut := bytes.Index(with, escposCutPartial())
	if at < 0 {
		t.Fatalf("un ticket con openDrawer debe llevar el pulso del cajón: % x", with)
	}
	if cut >= 0 && cut < at {
		t.Fatalf("el pulso debe ir antes del corte (pulso %d, corte %d)", at, cut)
	}
	without := buildTicketBytes("NOTA DE VENTA NV01-1", []string{"Pan x 5"}, nil, false, true, "", nil, "80mm", 0)
	if bytes.Contains(without, drawerPulse) {
		t.Fatalf("sin openDrawer el ticket no abre el cajón")
	}
}

func TestRunDrawerJobAbreUnaSolaVezYAvisaAlGateway(t *testing.T) {
	sent := captureRaw(t)
	srv := newDrawerTestServer(t)
	var reports []WSJobResultPayload
	srv.SetWSReporter(func(r WSJobResultPayload) error { reports = append(reports, r); return nil })

	srv.RunDrawerJob("pj_1", "XP-80T")
	srv.RunDrawerJob("pj_1", "XP-80T") // reenvío al reconectar: no vuelve a abrir

	got := sent()
	if len(got) != 1 {
		t.Fatalf("el cajón se abrió %d veces, se esperaba 1", len(got))
	}
	if got[0].printer != "XP-80T" || !bytes.Equal(got[0].data, buildDrawerBytes()) {
		t.Fatalf("salió %q % x", got[0].printer, got[0].data)
	}
	if len(reports) != 2 || reports[0].Status != "printed" || reports[0].JobID != "pj_1" || reports[0].PrintedAt == nil {
		t.Fatalf("informe al gateway: %+v", reports)
	}
}

func TestRunDrawerJobSinImpresoraFallaSinAbrir(t *testing.T) {
	sent := captureRaw(t)
	srv := newDrawerTestServer(t)
	var reports []WSJobResultPayload
	srv.SetWSReporter(func(r WSJobResultPayload) error { reports = append(reports, r); return nil })

	srv.RunDrawerJob("pj_2", "")
	if len(sent()) != 0 {
		t.Fatalf("sin impresora no se manda nada")
	}
	if len(reports) != 1 || reports[0].Status != "failed" || reports[0].ErrorMessage == "" {
		t.Fatalf("debe informar el fallo: %+v", reports)
	}
}

func TestWSJobDrawerLlegaComoCajon(t *testing.T) {
	sent := captureRaw(t)
	srv := newDrawerTestServer(t)
	done := make(chan WSJobResultPayload, 1)
	srv.SetWSReporter(func(r WSJobResultPayload) error { done <- r; return nil })
	client := NewWSClient(WSClientConfig{}, srv)

	raw, _ := json.Marshal(WSJobPayload{JobID: "pj_3", PrinterName: "XP-80T", TargetFormat: "drawer", OpenDrawer: true})
	client.handleJob(raw)

	select {
	case r := <-done:
		if r.Status != "printed" {
			t.Fatalf("resultado %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("el trabajo del cajón no informó")
	}
	got := sent()
	if len(got) != 1 || !bytes.Equal(got[0].data, buildDrawerBytes()) {
		t.Fatalf("un trabajo drawer debe mandar SOLO el pulso: %+v", got)
	}
}

func TestPostDrawerOpen(t *testing.T) {
	sent := captureRaw(t)
	srv := newDrawerTestServer(t)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/drawer/open", strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	rec := post(`{"jobId":"pj_4","printerName":"XP-80T"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /drawer/open = %d %s", rec.Code, rec.Body.String())
	}
	again := post(`{"jobId":"pj_4","printerName":"XP-80T"}`)
	if again.Code != http.StatusOK || !strings.Contains(again.Body.String(), `"duplicate":true`) {
		t.Fatalf("el mismo trabajo no se repite: %d %s", again.Code, again.Body.String())
	}
	if len(sent()) != 1 {
		t.Fatalf("el cajón se abrió %d veces", len(sent()))
	}

	if rec := post(`{"jobId":"pj_5"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("sin impresora configurada debe pedirla: %d", rec.Code)
	}
}
