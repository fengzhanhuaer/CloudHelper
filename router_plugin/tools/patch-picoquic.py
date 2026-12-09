"""Add CloudHelper request handling to the pinned picoquic source."""
import sys
from pathlib import Path

root = Path(sys.argv[1]) / "picohttp"


def replace(path, old, new):
    source = path.read_text()
    if source.count(old) != 1:
        raise SystemExit(f"picoquic source changed: {path.name}")
    path.write_text(source.replace(old, new))


replace(root / "h3zero.h", "typedef struct st_h3zero_header_parts_t {", """#define CHVR_PICO_AUTH_FIELDS 8
extern const char *const chvr_auth_names[CHVR_PICO_AUTH_FIELDS];
typedef struct st_h3zero_header_parts_t {
    const uint8_t *chvr_auth[CHVR_PICO_AUTH_FIELDS];
    size_t chvr_auth_length[CHVR_PICO_AUTH_FIELDS];""")

replace(root / "h3zero.c",
        "    uint8_t deHuff[256];\n\n    if (bytes >= bytes_max || bytes == NULL)",
        """    uint8_t deHuff[16384];
    int chvr_index = (header == http_header_authorization) ? 0 :
        (int)header - (int)http_header_max;

    if (bytes >= bytes_max || bytes == NULL)""")
replace(root / "h3zero.c", "                switch (header) {\n                case http_pseudo_header_method:",
        """                if (chvr_index >= 0 && chvr_index < CHVR_PICO_AUTH_FIELDS) {
                    if (memchr(decoded, 0, decoded_length) || memchr(decoded, '\\r', decoded_length) ||
                        memchr(decoded, '\\n', decoded_length))
                        return NULL;
                    bytes = h3zero_parse_qpack_header_value_string(bytes, decoded, decoded_length,
                        &parts->chvr_auth[chvr_index], &parts->chvr_auth_length[chvr_index]);
                }
                switch (header) {
                case http_pseudo_header_method:""")
replace(root / "h3zero.c", "    if (name_length > 0) {\n        for (int i = 0; interesting_header_name",
        """    for (size_t i = 0; i < CHVR_PICO_AUTH_FIELDS; ++i) {
        if (name_length == strlen(chvr_auth_names[i]) &&
            memcmp(name, chvr_auth_names[i], name_length) == 0)
            return i == 0 ? http_header_authorization : http_header_max + (int)i;
    }
    if (name_length > 0) {
        for (int i = 0; interesting_header_name""")
replace(root / "h3zero.c", "void h3zero_release_header_parts(h3zero_header_parts_t* header)\n{",
        """void h3zero_release_header_parts(h3zero_header_parts_t* header)
{
    for (size_t i = 0; i < CHVR_PICO_AUTH_FIELDS; ++i) {
        free((void *)header->chvr_auth[i]);
        header->chvr_auth[i] = NULL;
        header->chvr_auth_length[i] = 0;
    }""")

replace(root / "webtransport.c", "int picowt_format_connect_frame(",
        """extern uint8_t *chvr_pico_connect_headers(uint8_t *, uint8_t *);
int picowt_format_connect_frame(""")
path = root / "webtransport.c"
source = path.read_text()
start = source.index("    if (bytes == NULL)", source.index("int picowt_format_connect_frame"))
source = source[:start] + "    if (bytes != NULL) bytes = chvr_pico_connect_headers(bytes, bytes_max);\n" + source[start:]
path.write_text(source)

# WebTransport CONNECT carries the node ticket. Enlarge only its scratch buffer.
source = path.read_text().replace("stream_ctx->frame", "frame")
source = source.replace("sizeof(frame)", "frame_size")
start = source.index("    uint8_t* bytes = frame;", source.index("int picowt_format_connect_frame"))
source = source[:start] + """    uint8_t *frame = stream_ctx->chvr_connect_frame ?
        stream_ctx->chvr_connect_frame : stream_ctx->frame;
    size_t frame_size = stream_ctx->chvr_connect_frame ? 12288 : sizeof(stream_ctx->frame);
""" + source[start:]
path.write_text(source)
replace(root / "h3zero_common.h", "uint8_t frame[PICOHTTP_SERVER_FRAME_MAX];",
        """uint8_t frame[PICOHTTP_SERVER_FRAME_MAX];
        uint8_t *chvr_connect_frame;
        int chvr_reject_status;""")
replace(path, "    int ret;\n    size_t connect_length = 0;",
        "    int ret;\n    uint8_t frame[12288];\n    size_t connect_length = 0;")
replace(path, "        ret = picowt_format_connect_frame(stream_ctx,\n            pending->authority,",
        "        stream_ctx->chvr_connect_frame = frame;\n        ret = picowt_format_connect_frame(stream_ctx,\n            pending->authority,")
replace(path, "            pending->extra_length, &connect_length);",
        "            pending->extra_length, &connect_length);\n        stream_ctx->chvr_connect_frame = NULL;")
replace(path, "        size_t connect_length = 0;",
        "        uint8_t frame[12288];\n        size_t connect_length = 0;")
replace(path, "                ret = picowt_format_connect_frame(stream_ctx, authority, path,",
        "                stream_ctx->chvr_connect_frame = frame;\n                ret = picowt_format_connect_frame(stream_ctx, authority, path,")
replace(path, "                    wt_available_protocols, extra, extra_length, &connect_length);",
        "                    wt_available_protocols, extra, extra_length, &connect_length);\n                stream_ctx->chvr_connect_frame = NULL;")

replace(root / "h3zero_common.c",
        'o_bytes = h3zero_create_error_frame(o_bytes, o_bytes_max, "501", H3ZERO_USER_AGENT_STRING);\n\t\t\t\t\t}\n\t\t\t\t\telse {',
        'o_bytes = h3zero_create_error_frame(o_bytes, o_bytes_max, stream_ctx->chvr_reject_status ? "401" : "501", H3ZERO_USER_AGENT_STRING);\n\t\t\t\t\t}\n\t\t\t\t\telse {')
replace(root / "h3zero_common.c", "int h3zero_process_request_frame(",
        "extern int chvr_pico_public_request(picoquic_cnx_t *, h3zero_stream_ctx_t *);\nint h3zero_process_request_frame(")
replace(root / "h3zero_common.c", "\t/* Prepare response header */\n\tuint8_t buffer[1024];",
        """\tif (stream_ctx->ps.stream_state.header.method != h3zero_method_connect)
\t\treturn chvr_pico_public_request(cnx, stream_ctx);

\t/* Prepare response header */
\tuint8_t buffer[1024];""")
