add_executable(quic-carrier
    ${CHVR_ROOT}/src/quic_carrier.c
    ${CHVR_ROOT}/src/camouflage.c
    ${CHVR_ROOT}/src/common.c
    ${CHVR_ROOT}/src/cache.c
    ${CHVR_ROOT}/src/transport_dns.c
    ${CHVR_ROOT}/src/tls.c)
target_include_directories(quic-carrier PRIVATE
    ${CHVR_ROOT}/include ${PTLS_INCLUDE_DIRS} ${CHVR_DEP_INCLUDE} ${OPENSSL_INCLUDE_DIR})
target_compile_options(quic-carrier PRIVATE -Wall -Wextra -Werror -Wformat=2 -fstack-protector-strong)
target_compile_definitions(quic-carrier PRIVATE VR_VERSION="${CHVR_VERSION}")
target_link_libraries(quic-carrier PRIVATE
    picohttp-core picoquic-log picoquic-core OpenSSL::SSL OpenSSL::Crypto ${CHVR_JSON_C} Threads::Threads)
