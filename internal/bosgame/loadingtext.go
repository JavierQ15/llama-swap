package bosgame

import (
	"fmt"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/router"
)

// LoadingText is what a chat client sees (as reasoning) while the model it
// asked for loads: a plain Spanish notice and the real admission phase
// instead of upstream's English jokes.
func (g *Guard) LoadingText() *router.LoadingText {
	return &router.LoadingText{
		Header: func(id string) string {
			return fmt.Sprintf("El modelo %s no estaba cargado: se está cargando ahora. Puede tardar unos minutos; la respuesta empezará sola.", id)
		},
		Status: func(id string, elapsed time.Duration) string {
			return fmt.Sprintf("%s (%s)", g.describeLoad(id), formatElapsed(elapsed))
		},
		Done: func(elapsed time.Duration) string {
			return fmt.Sprintf("Modelo listo en %s.", formatElapsed(elapsed))
		},
	}
}

func (g *Guard) describeLoad(id string) string {
	p, ok := g.Process(id)
	if !ok {
		return "Preparando la carga"
	}
	switch p.Phase() {
	case PhaseQueued:
		snap := g.Snapshot()
		var ahead []string
		for _, a := range snap.Active {
			ahead = append(ahead, a.Model)
		}
		if len(ahead) > 0 {
			return "En cola: antes termina de cargarse " + strings.Join(ahead, ", ")
		}
		if snap.Held {
			return "En cola: llama-swap está aplicando una configuración nueva"
		}
		return "En cola de carga"
	case PhaseMemory:
		return "Esperando a que se libere memoria de otros modelos"
	case PhaseLoading:
		return "Cargando el modelo en la GPU"
	case PhaseWarmup:
		return "Comprobando que el modelo responde"
	}
	return "Liberando sitio: descargando otros modelos"
}

func formatElapsed(d time.Duration) string {
	s := int(d.Seconds())
	if s < 60 {
		return fmt.Sprintf("%d s", s)
	}
	return fmt.Sprintf("%d min %02d s", s/60, s%60)
}
