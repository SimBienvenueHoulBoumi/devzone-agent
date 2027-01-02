package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/SimBienvenueHoulBoumi/devzone-agent/internal/pagecache"
)

const (
	// FreeCacheCommand : commande de l'agent qui libère le cache des pods, lancée dans un Job.
	FreeCacheCommand = "free-cache"
	// cacheInterval : au plus une libération par intervalle ; le cache utile se reconstitue entre-temps.
	cacheInterval = 10 * time.Minute
	// cacheSettled : délai avant que la mesure du cluster montre l'effet d'une libération, et avant qu'un service retiré
	// ou endormi soit vraiment arrêté.
	cacheSettled = 3 * time.Minute
)

// cacheHost : ce qu'il faut savoir de la machine pour y libérer le cache.
type cacheHost interface {
	// AgentImage : image en place de l'agent, déjà sur la machine ; nodes : nombre de machines du cluster.
	AgentImage(ctx context.Context) (image string, nodes int, err error)
}

// cacheState : libération du cache ; les instants sont nuls tant que rien n'a eu lieu.
type cacheState struct {
	// released : dernier service retiré ou endormi, dont le cache est encore à rendre. freed : dernière libération.
	released, freed time.Time
	// job : Job en cours ; off : la machine ne sait pas le faire, rien n'est retenté.
	job string
	off bool
}

// release note qu'un service vient de rendre sa mémoire : son cache reste à libérer.
func (in *Installer) release() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.cache.released = in.now()
}

// freeCache libère le cache des pods si la mémoire manque, ou après le retrait ou la veille d'un service. recent : une
// libération vient d'avoir lieu et la mesure ne la montre pas encore ; endormir un service serait prématuré.
func (in *Installer) freeCache(ctx context.Context, memory *MemoryStatus, short bool, logger *slog.Logger) (recent bool, err error) {
	host, ok := in.cluster.(cacheHost)
	if !ok || memory == nil || !memory.Automatic {
		return false, nil
	}
	in.mu.Lock()
	c, now := in.cache, in.now()
	in.mu.Unlock()
	if c.off {
		return false, nil
	}
	if c.job != "" {
		job, found, err := in.cluster.JobState(ctx, agentNamespace, c.job)
		if err != nil {
			return false, err
		}
		if found && job.Failed {
			in.updateCache(func(s *cacheState) { s.off, s.job = true, "" })
			logger.Warn("cache of the pods not freed, not tried again", "reason", firstNonEmpty(job.Message, "unknown"))
			return false, nil
		}
		if !found || job.Done {
			in.updateCache(func(s *cacheState) { s.job = "" })
		}
	}
	if !c.freed.IsZero() && now.Sub(c.freed) < cacheInterval {
		return now.Sub(c.freed) < cacheSettled, nil
	}
	released := !c.released.IsZero() && now.Sub(c.released) >= cacheSettled
	if !released && !short {
		return false, nil
	}
	if !in.work.TryLock() {
		return false, nil
	}
	defer in.work.Unlock()
	in.mu.Lock()
	busy := in.phase == PhaseInstalling || in.phase == PhaseApplying
	in.mu.Unlock()
	if updating, err := in.updating(ctx); err != nil || busy || updating {
		return false, err
	}
	image, nodes, err := host.AgentImage(ctx)
	if err != nil {
		return false, fmt.Errorf("free the cache: %w", err)
	}
	if nodes != 1 {
		// Un cluster de plusieurs machines n'est pas un poste de développement : sa mémoire n'est pas à nous.
		in.updateCache(func(s *cacheState) { s.off = true })
		return false, nil
	}
	name := fmt.Sprintf("devzone-free-cache-%d", now.Unix())
	if err := in.cluster.Apply(ctx, cacheJob(name, image)); err != nil {
		return false, fmt.Errorf("free the cache: %w", err)
	}
	in.updateCache(func(s *cacheState) {
		s.freed, s.job = now, name
		if released && s.released.Equal(c.released) {
			s.released = time.Time{}
		}
	})
	logger.Info("freeing the cache of the pods", "used", memory.Used, "total", memory.Total, "afterRelease", released)
	return true, nil
}

func (in *Installer) updateCache(change func(*cacheState)) {
	in.mu.Lock()
	defer in.mu.Unlock()
	change(&in.cache)
}

// cacheJob : root sans aucun privilège, et seulement les groupes de contrôle de la machine. Le système refuse l'écriture
// à un autre utilisateur.
func cacheJob(name, image string) *unstructured.Unstructured {
	labels := map[string]any{ManagedLabel: "true"}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"name": name, "namespace": agentNamespace, "labels": labels},
		"spec": map[string]any{
			"backoffLimit": int64(0), "activeDeadlineSeconds": int64(60), "ttlSecondsAfterFinished": int64(cacheInterval.Seconds()),
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"restartPolicy": "Never", "automountServiceAccountToken": false,
					"containers": []any{map[string]any{
						"name": "free-cache", "image": image, "args": []any{FreeCacheCommand},
						"terminationMessagePolicy": "FallbackToLogsOnError",
						"securityContext": map[string]any{
							"runAsUser": int64(0), "runAsNonRoot": false, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
							"capabilities": map[string]any{"drop": []any{"ALL"}},
						},
						"resources": map[string]any{
							"requests": map[string]any{"cpu": "10m", "memory": "16Mi"},
							"limits":   map[string]any{"memory": "64Mi"},
						},
						"volumeMounts": []any{map[string]any{"name": "cgroup", "mountPath": pagecache.Root}},
					}},
					"volumes": []any{map[string]any{"name": "cgroup", "hostPath": map[string]any{"path": pagecache.Root, "type": "Directory"}}},
				},
			},
		},
	}}
}

// AgentImage lit l'image du déploiement de l'agent et compte les machines.
func (k *Kube) AgentImage(ctx context.Context) (image string, nodes int, err error) {
	list, err := k.dyn.Resource(nodeResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", 0, err
	}
	d, err := k.dyn.Resource(deploymentResource).Namespace(agentNamespace).Get(ctx, agentName, metav1.GetOptions{})
	if err != nil {
		return "", 0, err
	}
	containers, _, _ := unstructured.NestedSlice(d.Object, "spec", "template", "spec", "containers")
	for _, item := range containers {
		if c, ok := item.(map[string]any); ok && c["name"] == "agent" {
			image, _ = c["image"].(string)
		}
	}
	if image == "" {
		return "", 0, errors.New("the agent has no image")
	}
	return image, len(list.Items), nil
}
