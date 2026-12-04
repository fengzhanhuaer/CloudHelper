package core

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type probeRouteConfigStore struct {
	mu        sync.RWMutex
	persistMu sync.Mutex
	path      string
	data      probeRouteConfigStoreData
}

type probeRouteConfigStoreData struct {
	DNSUpstreams                probeDNSUpstreams               `json:"dns_upstreams"`
	VirtualRouter               probeVirtualRouterConfig        `json:"virtual_router,omitempty"`
	VirtualRouterFakeIP         probeVirtualRouterFakeIPLibrary `json:"virtual_router_fake_ip,omitempty"`
	SpecialExitLibrary          probeSpecialExitLibrary         `json:"special_exit_library,omitempty"`
	SpecialExits                []probeSpecialExitConfig        `json:"special_exits,omitempty"`
	DoH                         probeControllerDoHConfig        `json:"doh,omitempty"`
	TopologyMatrixHiddenNodeIDs []string                        `json:"topology_matrix_hidden_node_ids,omitempty"`
}

var ProbeRouteConfigStore *probeRouteConfigStore

func initProbeRouteConfigStore() {
	storePath := filepath.Join(dataDir, probeRouteConfigStoreFile)
	ProbeRouteConfigStore = &probeRouteConfigStore{
		path: storePath,
		data: probeRouteConfigStoreData{
			DNSUpstreams:        defaultProbeDNSUpstreams(),
			VirtualRouter:       defaultProbeVirtualRouterConfig(),
			VirtualRouterFakeIP: defaultProbeVirtualRouterFakeIPLibrary(),
			SpecialExitLibrary:  probeSpecialExitLibrary{Subscriptions: []probeSpecialExitSubscription{}, Proxies: []map[string]interface{}{}, ProxySourceIDs: map[string]string{}},
			SpecialExits:        []probeSpecialExitConfig{},
			DoH:                 defaultProbeControllerDoHConfig(),
		},
	}

	if _, err := os.Stat(storePath); err == nil {
		content, readErr := os.ReadFile(storePath)
		if readErr != nil {
			log.Fatalf("failed to read probe route config store: %v", readErr)
		}
		if len(strings.TrimSpace(string(content))) > 0 {
			var raw probeRouteConfigStoreData
			if unmarshalErr := json.Unmarshal(content, &raw); unmarshalErr != nil {
				log.Fatalf("failed to parse probe route config store: %v", unmarshalErr)
			}
			if raw.DNSUpstreams.Validate() == nil {
				ProbeRouteConfigStore.data.DNSUpstreams = raw.DNSUpstreams
			}
			ProbeRouteConfigStore.data.VirtualRouter = normalizeProbeVirtualRouterConfig(raw.VirtualRouter)
			ProbeRouteConfigStore.data.VirtualRouterFakeIP = normalizeProbeVirtualRouterFakeIPLibrary(raw.VirtualRouterFakeIP)
			library, libraryErr := normalizeProbeSpecialExitLibrary(raw.SpecialExitLibrary, nil)
			if libraryErr != nil {
				log.Fatalf("failed to normalize probe special exit library: %v", libraryErr)
			}
			ProbeRouteConfigStore.data.SpecialExitLibrary = library
			ProbeRouteConfigStore.data.SpecialExits = normalizeProbeSpecialExitConfigs(raw.SpecialExits)
			ProbeRouteConfigStore.data.DoH = normalizeProbeControllerDoHConfig(raw.DoH)
			ProbeRouteConfigStore.data.TopologyMatrixHiddenNodeIDs = raw.TopologyMatrixHiddenNodeIDs
			var storedFields map[string]json.RawMessage
			if mapErr := json.Unmarshal(content, &storedFields); mapErr == nil {
				if _, hadLegacyLinuxRouters := storedFields["linux_routers"]; hadLegacyLinuxRouters {
					if saveErr := ProbeRouteConfigStore.SaveWithoutAutoBackup(); saveErr != nil {
						log.Fatalf("failed to remove legacy controller linux router config: %v", saveErr)
					}
				}
			}
		}
	} else if os.IsNotExist(err) {
		if saveErr := ProbeRouteConfigStore.Save(); saveErr != nil {
			log.Fatalf("failed to initialize probe route config store: %v", saveErr)
		}
	} else {
		log.Fatalf("failed to check probe route config store: %v", err)
	}

	reconciled, changed := reconcileProbeSpecialExitConfigsWithRouteRules(
		ProbeRouteConfigStore.data.SpecialExits,
		ProbeRouteConfigStore.data.VirtualRouter.RouteRules,
		time.Now().UTC(),
	)
	ProbeRouteConfigStore.data.SpecialExits = reconciled
	if changed {
		if saveErr := ProbeRouteConfigStore.SaveWithoutAutoBackup(); saveErr != nil {
			log.Fatalf("failed to reconcile probe special exit rules: %v", saveErr)
		}
	}

	log.Println("Probe route config datastore initialized at", storePath)
}

func (s *probeRouteConfigStore) Save() error {
	return s.save(true)
}

func (s *probeRouteConfigStore) SaveWithoutAutoBackup() error {
	return s.save(false)
}

func (s *probeRouteConfigStore) update(mutator func(*probeRouteConfigStoreData) error) error {
	return s.updateWithBackup(mutator, true)
}

func (s *probeRouteConfigStore) updateWithBackup(mutator func(*probeRouteConfigStoreData) error, triggerBackup bool) error {
	s.persistMu.Lock()
	s.mu.Lock()
	current, err := json.Marshal(s.data)
	if err != nil {
		s.mu.Unlock()
		s.persistMu.Unlock()
		return err
	}
	var working probeRouteConfigStoreData
	if err = json.Unmarshal(current, &working); err != nil {
		s.mu.Unlock()
		s.persistMu.Unlock()
		return err
	}
	if err = mutator(&working); err != nil {
		s.mu.Unlock()
		s.persistMu.Unlock()
		return err
	}
	content, err := json.MarshalIndent(working, "", "  ")
	if err == nil {
		err = os.WriteFile(s.path, content, 0o600)
	}
	if err == nil {
		err = os.Chmod(s.path, 0o600)
	}
	if err != nil {
		s.mu.Unlock()
		s.persistMu.Unlock()
		return err
	}
	s.data = working
	s.mu.Unlock()
	s.persistMu.Unlock()
	if triggerBackup {
		triggerAutoBackupControllerDataAsync("probe_route_config_store_save")
	}
	return nil
}

func (s *probeRouteConfigStore) save(triggerBackup bool) error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.mu.RLock()
	content, err := json.MarshalIndent(s.data, "", "  ")
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	if err := os.WriteFile(s.path, content, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(s.path, 0o600); err != nil {
		return err
	}
	if triggerBackup {
		triggerAutoBackupControllerDataAsync("probe_route_config_store_save")
	}
	return nil
}
