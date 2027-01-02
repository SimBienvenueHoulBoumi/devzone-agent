// Package pagecache rend le cache disque des pods à la machine : il compte comme mémoire utilisée, alors que le noyau
// peut relire ces fichiers. La mémoire des programmes n'est jamais touchée.
package pagecache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Root : arborescence des groupes de contrôle (cgroup v2) de la machine.
const Root = "/sys/fs/cgroup"

var (
	// ErrUnsupported : la machine ne sait pas le faire (cgroup v1, ou noyau antérieur à 5.19).
	ErrUnsupported = errors.New("this system cannot free the cache of the pods")
	// ErrSwap : le noyau écrirait la mémoire des programmes sur le disque au lieu de lâcher le cache.
	ErrSwap = errors.New("swap is on and the kernel cannot leave it out")
)

// Free libère les trois quarts du cache des pods, les fichiers les moins récemment lus d'abord, et renvoie la mémoire
// rendue, en octets. Pourquoi pas tout : ce qui sert en ce moment serait aussitôt relu sur le disque.
func Free(root, swaps string) (int64, error) {
	group, err := podsGroup(root)
	if err != nil {
		return 0, err
	}
	before, err := cached(group)
	if err != nil {
		return 0, err
	}
	want := strconv.FormatInt(before/4*3, 10)
	if before/4*3 == 0 {
		return 0, nil
	}
	file := filepath.Join(group, "memory.reclaim")
	// Les noyaux récents acceptent de laisser l'échange de côté ; les autres refusent l'argument.
	err = write(file, want+" swappiness=0")
	if errors.Is(err, syscall.EINVAL) {
		if swapping(group, swaps) {
			return 0, ErrSwap
		}
		err = write(file, want)
	}
	// EAGAIN : le noyau a rendu moins que demandé, le reste sert.
	if err != nil && !errors.Is(err, syscall.EAGAIN) {
		return 0, fmt.Errorf("free the cache: %w", err)
	}
	after, err := cached(group)
	return max(0, before-after), err
}

// podsGroup trouve le groupe qui contient tous les pods, selon le pilote de cgroup de kubelet.
func podsGroup(root string) (string, error) {
	for _, name := range []string{"kubepods.slice", "kubepods"} {
		group := filepath.Join(root, name)
		if _, err := os.Stat(filepath.Join(group, "memory.reclaim")); err == nil {
			return group, nil
		}
	}
	return "", ErrUnsupported
}

// cached : cache disque du groupe, en octets.
func cached(group string) (int64, error) {
	raw, err := os.ReadFile(filepath.Join(group, "memory.stat"))
	if err != nil {
		return 0, err
	}
	var sum int64
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) == 2 && (f[0] == "active_file" || f[0] == "inactive_file") {
			n, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("memory.stat: %w", err)
			}
			sum += n
		}
	}
	return sum, nil
}

// swapping : la machine a un espace d'échange, et les pods y ont droit. Dans le doute, oui.
func swapping(group, swaps string) bool {
	if limit, err := os.ReadFile(filepath.Join(group, "memory.swap.max")); err == nil && strings.TrimSpace(string(limit)) == "0" {
		return false
	}
	raw, err := os.ReadFile(swaps)
	// Une ligne de titre, puis une par espace d'échange.
	return err != nil || len(strings.Split(strings.TrimSpace(string(raw)), "\n")) > 1
}

// write écrit en un seul appel. Pourquoi pas os.WriteFile : ce fichier répond EAGAIN, que Go prendrait pour une attente,
// sans fin.
func write(file, text string) error {
	fd, err := syscall.Open(file, syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	_, err = syscall.Write(fd, []byte(text))
	return err
}
