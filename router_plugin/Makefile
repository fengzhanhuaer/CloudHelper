CC ?= cc
.DEFAULT_GOAL := all
BUILD ?= bin/native
VERSION ?= v$(or $(shell cat ../version 2>/dev/null | tr -d '\r\n'),0.0.0)-dev
CPPFLAGS += -Iinclude $(DEP_CPPFLAGS)
CPPFLAGS += -include $(BUILD)/build-version.h
CFLAGS ?= -Os -g
CFLAGS += -std=c99 -Wall -Wextra -Werror -Wformat=2 -fstack-protector-strong -ffunction-sections -fdata-sections
LDLIBS += -lcurl -lssl -lcrypto -ljson-c -lpthread
LDFLAGS += $(DEP_LDFLAGS) -Wl,--gc-sections -Wl,-z,relro,-z,now
CORE = src/observe.c src/tun_reader.c src/tun_writer.c src/log.c src/ip_blacklist.c src/camouflage.c src/cache.c src/gateway.c src/report.c src/telemetry.c src/common.c src/config.c src/wire.c src/dns.c src/dns_upstream.c src/transport_dns.c src/policy.c src/auth.c src/controller.c src/controller_link.c src/websocket.c src/tls.c src/packet.c src/tls_sniff.c src/quic_helper.c
RUNTIME = src/main.c src/upgrade.c src/engine.c src/address_update.c src/policy_update.c src/carrier.c src/dataplane.c src/mapping.c src/platform.c src/dns_service.c src/dns_filter.c src/measure.c src/control.c src/network_monitor.c src/tcp_proxy.c src/external_speed.c
.PHONY: all test clean FORCE
FORCE:
$(BUILD)/build-version.h: FORCE | $(BUILD)
	@printf '#define VR_VERSION "%s"\n' '$(VERSION)' > $@.new
	@cmp -s $@.new $@ && rm $@.new || mv $@.new $@
$(BUILD)/cloudhelper-router-plugin $(BUILD)/httpd-bridge.so $(BUILD)/httpd-fixture $(BUILD)/test-core $(BUILD)/test-logs $(BUILD)/test-dataplane $(BUILD)/test-platform $(BUILD)/test-dns $(BUILD)/test-control $(BUILD)/test-certificate $(BUILD)/test-carrier $(BUILD)/test-measure $(BUILD)/test-gateway $(BUILD)/test-cache $(BUILD)/test-mapping $(BUILD)/dns-query-fixture $(BUILD)/test-dns-system $(BUILD)/test-httpd-profile: $(BUILD)/build-version.h
all: $(BUILD)/cloudhelper-router-plugin $(BUILD)/httpd-bridge.so
$(BUILD)/test-transport: $(CORE) src/platform.c tests/test_transport.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/platform.c tests/test_transport.c $(LDFLAGS) -Wl,--wrap=vr_controller_link_refresh_done $(LDLIBS) -o $@
$(BUILD)/test-platform-command: tests/test_platform_command.c src/platform.c src/common.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) -ffunction-sections -fdata-sections tests/test_platform_command.c src/common.c $(LDFLAGS) -Wl,--wrap=read -Wl,--wrap=waitpid -Wl,--wrap=fork -Wl,--wrap=posix_spawnp $(LDLIBS) -o $@
$(BUILD)/test-addresses: tests/test_addresses.c src/platform.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) tests/test_addresses.c $(LDFLAGS) -Wl,--wrap=posix_spawnp $(LDLIBS) -o $@
$(BUILD)/test-telemetry: $(CORE) src/carrier.c tests/test_telemetry.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/carrier.c tests/test_telemetry.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-controller-link: $(CORE) src/upgrade.c src/platform.c tests/test_controller_link.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/platform.c tests/test_controller_link.c $(LDFLAGS) -Wl,--wrap=vr_resolve_transport $(LDLIBS) -o $@
$(BUILD)/test-tls-connect: $(CORE) tests/test_tls_connect.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_tls_connect.c $(LDFLAGS) -Wl,--wrap=vr_resolve_transport $(LDLIBS) -o $@
$(BUILD)/httpd-bridge.so: src/httpd_bridge.c include/httpd_layout.h include/httpd_access.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) -fPIC -shared $< $(LDFLAGS) -ldl -o $@
$(BUILD)/httpd-fixture: tests/httpd_fixture.c | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) -fno-pie $(if $(filter bin/native,$(BUILD)),-no-pie,) -rdynamic $< $(LDFLAGS) -lssl -lcrypto -o $@
$(BUILD)/test-httpd-profile: tests/test_httpd_profile.c include/httpd_profile.h include/httpd_layout.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $< $(LDFLAGS) -o $@
$(BUILD)/test-httpd-access: tests/test_httpd_access.c include/httpd_access.h $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $< $(LDFLAGS) -o $@
$(BUILD):
	mkdir -p $@
$(BUILD)/cloudhelper-router-plugin: $(CORE) $(RUNTIME) $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) $(RUNTIME) $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-core: $(CORE) tests/test_core.c include/chvr.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_core.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-camouflage: $(CORE) src/platform.c tests/test_camouflage.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/platform.c tests/test_camouflage.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-tcp-window: tests/test_tcp_window.c include/tcp_window.h $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $< $(LDFLAGS) -o $@
test: $(BUILD)/test-core $(BUILD)/test-tcp-window
	$(BUILD)/test-core
	$(BUILD)/test-tcp-window
$(BUILD)/test-exits: $(CORE) $(RUNTIME) tests/test_exits.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) $(filter-out src/main.c,$(RUNTIME)) tests/test_exits.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-logs: $(CORE) tests/test_logs.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_logs.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-dataplane: $(CORE) src/dataplane.c src/mapping.c tests/test_dataplane.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/dataplane.c src/mapping.c tests/test_dataplane.c $(LDFLAGS) -Wl,--wrap=vr_controller_call -Wl,--wrap=vr_resolve4 -Wl,--wrap=vr_millis -Wl,--wrap=write $(LDLIBS) -o $@
$(BUILD)/test-platform: $(CORE) src/dataplane.c src/mapping.c src/platform.c src/tcp_proxy.c src/address_update.c src/external_speed.c tests/test_platform.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/dataplane.c src/mapping.c src/platform.c src/tcp_proxy.c src/address_update.c src/external_speed.c tests/test_platform.c $(LDFLAGS) -Wl,--wrap=posix_spawnp $(LDLIBS) -o $@

$(BUILD)/cloudhelper-router-plugin $(BUILD)/test-platform $(BUILD)/test-platform-command $(BUILD)/test-addresses $(BUILD)/test-control $(BUILD)/test-carrier $(BUILD)/test-policy-update $(BUILD)/test-routes $(BUILD)/test-upgrade $(BUILD)/test-controller-link: src/platform_address.h
$(BUILD)/test-dns: $(CORE) src/dns_service.c tests/test_dns_service.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_dns_service.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-dns-filter: $(CORE) src/dns_filter.c src/mapping.c tests/test_dns_filter.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/mapping.c tests/test_dns_filter.c $(LDFLAGS) -Wl,--wrap=vr_resolve_config4_all $(LDLIBS) -o $@
$(BUILD)/dns-filter-fixture: $(CORE) src/platform.c tests/dns_filter_fixture.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/platform.c tests/dns_filter_fixture.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-control: $(CORE) src/control.c src/network_monitor.c src/upgrade.c src/policy_update.c src/carrier.c src/mapping.c src/platform.c tests/test_control.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/control.c src/network_monitor.c src/upgrade.c src/policy_update.c src/carrier.c src/mapping.c src/platform.c tests/test_control.c $(LDFLAGS) -Wl,--wrap=vr_resolve_config4_all -Wl,--wrap=vr_resolve_transport -Wl,--wrap=curl_easy_perform $(LDLIBS) -o $@
$(BUILD)/test-certificate: $(CORE) tests/test_certificate.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_certificate.c $(LDFLAGS) -Wl,--wrap=vr_resolve_config4_all $(LDLIBS) -o $@
$(BUILD)/test-carrier: $(CORE) src/carrier.c src/measure.c src/platform.c src/policy_update.c src/mapping.c src/tcp_proxy.c src/external_speed.c tests/test_carrier.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/carrier.c src/measure.c src/platform.c src/policy_update.c src/mapping.c src/tcp_proxy.c src/external_speed.c tests/test_carrier.c $(LDFLAGS) -Wl,--wrap=vr_platform_quic_listen -Wl,--wrap=vr_platform_quic_stop $(LDLIBS) -o $@
$(BUILD)/test-tx: $(CORE) src/carrier.c tests/test_tx.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/carrier.c tests/test_tx.c $(LDFLAGS) -Wl,--wrap=SSL_read -Wl,--wrap=SSL_write -Wl,--wrap=SSL_get_error $(LDLIBS) -o $@
$(BUILD)/test-measure: $(CORE) src/measure.c tests/test_measure.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/measure.c tests/test_measure.c $(LDFLAGS) -Wl,--wrap=vr_millis $(LDLIBS) -o $@
$(BUILD)/test-policy-update: $(CORE) src/policy_update.c src/carrier.c src/mapping.c src/platform.c tests/test_policy_update.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/policy_update.c src/carrier.c src/mapping.c src/platform.c tests/test_policy_update.c $(LDFLAGS) -Wl,--wrap=vr_platform_exit_routes -Wl,--wrap=vr_controller_call $(LDLIBS) -o $@
$(BUILD)/test-routes: $(CORE) src/platform.c tests/test_routes.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/platform.c tests/test_routes.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-tls-proxy: $(CORE) src/tcp_proxy.c tests/test_tls_proxy.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/tcp_proxy.c tests/test_tls_proxy.c $(LDFLAGS) -Wl,--wrap=connect -Wl,--wrap=vr_resolve_config4 $(LDLIBS) -o $@
$(BUILD)/test-tcp-close: $(CORE) src/tcp_proxy.c tests/test_tcp_close.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_tcp_close.c $(LDFLAGS) -Wl,--wrap=vr_millis $(LDLIBS) -o $@
clean:
	rm -f $(BUILD)/cloudhelper-router-plugin $(BUILD)/test-core

$(BUILD)/test-upgrade: $(CORE) src/upgrade.c src/platform.c tests/test_upgrade.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/platform.c tests/test_upgrade.c $(LDFLAGS) -Wl,--wrap=fork -Wl,--wrap=posix_spawn $(LDLIBS) -o $@

$(BUILD)/test-gateway: $(CORE) tests/test_gateway.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_gateway.c $(LDFLAGS) $(LDLIBS) -o $@

$(BUILD)/test-cache: $(CORE) tests/test_cache.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_cache.c $(LDFLAGS) -Wl,--wrap=vr_controller_call $(LDLIBS) -o $@

$(BUILD)/test-mapping: $(CORE) src/mapping.c tests/test_mapping.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/mapping.c tests/test_mapping.c $(LDFLAGS) -Wl,--wrap=vr_controller_call -Wl,--wrap=time -Wl,--wrap=vr_millis -Wl,--wrap=vr_atomic_write $(LDLIBS) -o $@

$(BUILD)/dns-query-fixture: $(CORE) tests/dns_query_fixture.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/dns_query_fixture.c $(LDFLAGS) $(LDLIBS) -o $@

$(BUILD)/test-dns-system: $(CORE) tests/test_dns_system.c $(wildcard include/*.h) | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_dns_system.c $(LDFLAGS) -Wl,--wrap=vr_dns_exchange $(LDLIBS) -o $@

$(BUILD)/test-network-monitor: $(CORE) src/network_monitor.c tests/test_network_monitor.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/network_monitor.c tests/test_network_monitor.c $(LDFLAGS) $(LDLIBS) -o $@
$(BUILD)/test-path-selection: $(CORE) src/carrier.c src/measure.c src/external_speed.c tests/test_path_selection.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) src/carrier.c src/measure.c src/external_speed.c tests/test_path_selection.c $(LDFLAGS) -Wl,--wrap=json_object_new_object -Wl,--wrap=vr_frame_encode $(LDLIBS) -o $@

$(BUILD)/test-external-speed: $(CORE) tests/test_external_speed.c src/external_speed.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) -ffunction-sections -fdata-sections $(CORE) tests/test_external_speed.c $(LDFLAGS) $(LDLIBS) -o $@

$(BUILD)/test-observe: $(CORE) tests/test_observe.c $(wildcard include/*.h) $(BUILD)/build-version.h | $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CORE) tests/test_observe.c $(LDFLAGS) $(LDLIBS) -o $@
