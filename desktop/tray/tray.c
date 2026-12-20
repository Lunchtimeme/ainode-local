/*
 * ainode-tray — optional StatusNotifierItem client for the AINode manager.
 *
 * Adapted from the local strata-tray prototype. This variant talks only to the
 * loopback manager HTTP API; it does not touch the Docker socket and runs no
 * shell. Start/Stop AINode execute configured absolute paths directly.
 */

#include <cairo.h>
#include <curl/curl.h>
#include <gio/gio.h>
#include <json-c/json.h>
#include <libdbusmenu-glib/server.h>

#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define SNI "org.kde.StatusNotifierItem"
#define PATH_ITEM "/StatusNotifierItem"
#define WATCHER "org.kde.StatusNotifierWatcher"
#define PIX "a(iiay)"
#define TIP "(sa(iiay)ss)"
#define PROP(n, t) "<property name='" n "' type='" t "' access='read'/>"
static const char xml[] = "<node><interface name='" SNI "'>" PROP("Category", "s") PROP("Id", "s")
    PROP("Title", "s") PROP("Status", "s") PROP("IconName", "s") PROP("IconPixmap", PIX)
        PROP("ToolTip", TIP) PROP("Menu", "o")
            PROP("ItemIsMenu", "b") "<signal name='NewIcon'/><signal name='NewToolTip'/>"
                                    "<signal name='NewStatus'><arg type='s'/></signal></interface></node>";

#define MANAGER_STATUS_URL "http://127.0.0.1:8787/api/status"
#define MANAGER_ACTION_URL "http://127.0.0.1:8787/api/action"
#define POLL_INTERVAL_US (3 * G_USEC_PER_SEC)
#define STATUS_TIMEOUT_MS 4000L
#define ACTION_TIMEOUT_MS 300000L
#define CONNECT_TIMEOUT_MS 2000L
#define KEY_MAX 4096
#define STATUS_BODY_MAX (256 * 1024)

static GDBusConnection *bus;

enum { ST_UNKNOWN, ST_LOADING, ST_UNLOADING, ST_UNLOADED, ST_READY, ST_BUSY };

struct snapshot {
    gboolean valid;
    guint64 total_mib, used_mib, reserve_mib, available_mib, committed_mib;
    gboolean paused;
    int strata;
    gboolean strata_active, has_strata;
    char error[200];
};

static struct snapshot state;

typedef struct {
    char *start_ainode;
    char *stop_ainode;
    char *dashboard_url;
    char config_error[200];
} Config;
static Config cfg;

enum {
    ITEM_START = 0,
    ITEM_STOP,
    ITEM_LOAD,
    ITEM_UNLOAD,
    ITEM_RELEASE,
    ITEM_PAUSE,
    ITEM_RESUME,
    ITEM_DASHBOARD,
    ITEM_COUNT
};
static const char *labels[ITEM_COUNT] = {
    "Start AINode", "Stop AINode", "Load Strata", "Unload Strata",
    "Release GPU",  "Pause",        "Resume",        "Open Dashboard",
};
static DbusmenuMenuitem *items[ITEM_COUNT];
static guint pending_mask;
static gboolean start_busy, stop_busy;
static char action_error[200];
static char tooltip_description[1024];

static GMutex refresh_lock;
static GCond refresh_cond;
static gboolean refresh_pending;

static void wipe(void *ptr, size_t len) {
    volatile unsigned char *p = ptr;
    while (len--)
        *p++ = 0;
}

static void set_error(char *buf, size_t len, const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    g_vsnprintf(buf, len, fmt, ap);
    va_end(ap);
}

static void set_action_error(const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    g_vsnprintf(action_error, sizeof action_error, fmt, ap);
    va_end(ap);
}

static void set_config_error(const char *fmt, ...) {
    if (cfg.config_error[0])
        return;
    va_list ap;
    va_start(ap, fmt);
    g_vsnprintf(cfg.config_error, sizeof cfg.config_error, fmt, ap);
    va_end(ap);
}

static gboolean valid_executable(const char *path) {
    struct stat st;
    if (!path || !*path || !g_path_is_absolute(path))
        return FALSE;
    if (stat(path, &st) != 0 || !S_ISREG(st.st_mode))
        return FALSE;
    return access(path, X_OK) == 0;
}

static gboolean valid_dashboard_url(const char *url) {
    if (!url || !*url)
        return FALSE;
    gboolean http = g_ascii_strncasecmp(url, "http://", 7) == 0 && url[7] != '\0';
    gboolean https = g_ascii_strncasecmp(url, "https://", 8) == 0 && url[8] != '\0';
    if (!http && !https)
        return FALSE;
    for (const unsigned char *p = (const unsigned char *)url; *p; p++)
        if (*p <= 0x20 || *p == 0x7f)
            return FALSE;
    return TRUE;
}

static char *expand_home(const char *path) {
    if (!path)
        return NULL;
    if (strcmp(path, "~") == 0)
        return g_strdup(g_get_home_dir());
    if (g_str_has_prefix(path, "~/"))
        return g_build_filename(g_get_home_dir(), path + 2, NULL);
    return g_strdup(path);
}

static char *trim(char *s) {
    while (g_ascii_isspace(*s))
        s++;
    char *end = s + strlen(s);
    while (end > s && g_ascii_isspace(end[-1]))
        *--end = '\0';
    return s;
}

static void load_config(void) {
    cfg.dashboard_url = g_strdup("http://127.0.0.1:8787/");
    const char *env = g_getenv("AINODE_TRAY_CONFIG");
    gboolean explicit_path = env && *env;
    char *path = explicit_path
                     ? expand_home(env)
                     : g_build_filename(g_get_home_dir(), ".config", "ainode", "tray.conf", NULL);
    gchar *data = NULL;
    gsize len = 0;
    GError *err = NULL;
    if (g_file_get_contents(path, &data, &len, &err)) {
        char **lines = g_strsplit(data, "\n", -1);
        for (char **line = lines; line && *line; line++) {
            char *t = trim(*line);
            if (!*t || *t == '#')
                continue;
            char *eq = strchr(t, '=');
            if (!eq)
                continue;
            *eq = '\0';
            char *key = trim(t);
            char *val = trim(eq + 1);
            if (strcmp(key, "start_ainode") == 0) {
                g_free(cfg.start_ainode);
                cfg.start_ainode = *val ? g_strdup(val) : NULL;
            } else if (strcmp(key, "stop_ainode") == 0) {
                g_free(cfg.stop_ainode);
                cfg.stop_ainode = *val ? g_strdup(val) : NULL;
            } else if (strcmp(key, "dashboard_url") == 0) {
                g_free(cfg.dashboard_url);
                cfg.dashboard_url = *val ? g_strdup(val) : NULL;
            }
        }
        g_strfreev(lines);
        g_free(data);
    } else {
        if (explicit_path && !g_error_matches(err, G_FILE_ERROR, G_FILE_ERROR_NOENT))
            set_config_error("tray config file unreadable");
        else if (explicit_path)
            set_config_error("tray config file not found");
        g_clear_error(&err);
    }
    g_free(path);

    if (cfg.start_ainode && !valid_executable(cfg.start_ainode)) {
        set_config_error("start_ainode must be an absolute executable file");
        g_free(cfg.start_ainode);
        cfg.start_ainode = NULL;
    }
    if (cfg.stop_ainode && !valid_executable(cfg.stop_ainode)) {
        set_config_error("stop_ainode must be an absolute executable file");
        g_free(cfg.stop_ainode);
        cfg.stop_ainode = NULL;
    }
    if (cfg.dashboard_url && !valid_dashboard_url(cfg.dashboard_url)) {
        set_config_error("dashboard_url must be an http(s) URL");
        g_free(cfg.dashboard_url);
        cfg.dashboard_url = NULL;
    }
}

static char *load_manager_key(char *errbuf, size_t errlen) {
    const char *env = g_getenv("AINODE_MANAGER_KEY_FILE");
    char *path = (env && *env)
                     ? expand_home(env)
                     : g_build_filename(g_get_home_dir(), ".config", "ainode", "manager.key", NULL);
    char buf[KEY_MAX + 1];
    memset(buf, 0, sizeof buf);
    char *result = NULL;

    if (!g_path_is_absolute(path)) {
        set_error(errbuf, errlen, "manager key path must be absolute");
        goto out;
    }
    int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0) {
        int e = errno;
        if (e == ENOENT)
            set_error(errbuf, errlen, "manager key file missing");
        else if (e == ELOOP)
            set_error(errbuf, errlen, "manager key file must not be a symlink");
        else if (e == EACCES)
            set_error(errbuf, errlen, "manager key file unreadable");
        else
            set_error(errbuf, errlen, "manager key file cannot be opened");
        goto out;
    }
    struct stat st;
    if (fstat(fd, &st) != 0) {
        set_error(errbuf, errlen, "manager key file cannot be read");
        close(fd);
        goto out;
    }
    if (!S_ISREG(st.st_mode)) {
        set_error(errbuf, errlen, "manager key is not a regular file");
        close(fd);
        goto out;
    }
    if (st.st_uid != geteuid()) {
        set_error(errbuf, errlen, "manager key file is not owned by user");
        close(fd);
        goto out;
    }
    if ((st.st_mode & 0077) != 0) {
        set_error(errbuf, errlen, "manager key file permissions must be 0600");
        close(fd);
        goto out;
    }
    size_t total = 0;
    for (;;) {
        if (total >= KEY_MAX) {
            char extra;
            ssize_t n;
            do
                n = read(fd, &extra, 1);
            while (n < 0 && errno == EINTR);
            if (n > 0) {
                set_error(errbuf, errlen, "manager key file is too large");
                close(fd);
                goto out;
            }
            break;
        }
        ssize_t n = read(fd, buf + total, KEY_MAX - total);
        if (n < 0) {
            if (errno == EINTR)
                continue;
            set_error(errbuf, errlen, "manager key file cannot be read");
            close(fd);
            goto out;
        }
        if (n == 0)
            break;
        total += (size_t)n;
    }
    close(fd);
    buf[total] = '\0';

    char *start = buf;
    while (*start && g_ascii_isspace(*start))
        start++;
    char *end = start + strlen(start);
    while (end > start && g_ascii_isspace(end[-1]))
        *--end = '\0';
    if (!*start) {
        set_error(errbuf, errlen, "manager key file is empty");
        goto out;
    }
    for (const unsigned char *p = (const unsigned char *)start; *p; p++) {
        if (*p < 0x21 || *p > 0x7e) {
            set_error(errbuf, errlen, "manager key file contains invalid characters");
            goto out;
        }
    }
    result = g_strdup(start);

out:
    wipe(buf, sizeof buf);
    g_free(path);
    return result;
}

typedef struct {
    GString *s;
    gsize max;
    gboolean too_big;
} Response;

static size_t collect_cb(char *ptr, size_t size, size_t nmemb, void *data) {
    size_t n = size * nmemb;
    Response *r = data;
    if (n > r->max || r->s->len > r->max - n) {
        r->too_big = TRUE;
        return 0;
    }
    g_string_append_len(r->s, ptr, n);
    return n;
}

static size_t discard_cb(char *ptr, size_t size, size_t nmemb, void *data) {
    (void)ptr;
    (void)data;
    return size * nmemb;
}

static struct curl_slist *make_headers(const char *key, gboolean json) {
    char *header = g_strdup_printf("Authorization: Bearer %s", key);
    struct curl_slist *list = curl_slist_append(NULL, header);
    wipe(header, strlen(header));
    g_free(header);
    if (json && list)
        list = curl_slist_append(list, "Content-Type: application/json");
    return list;
}

static void free_headers(struct curl_slist *list) {
    for (struct curl_slist *p = list; p; p = p->next)
        if (p->data)
            wipe(p->data, strlen(p->data));
    curl_slist_free_all(list);
}

static void curl_base(CURL *h) {
    curl_easy_setopt(h, CURLOPT_NOSIGNAL, 1L);
    curl_easy_setopt(h, CURLOPT_PROXY, "");
    curl_easy_setopt(h, CURLOPT_FOLLOWLOCATION, 0L);
    curl_easy_setopt(h, CURLOPT_CONNECTTIMEOUT_MS, CONNECT_TIMEOUT_MS);
}

static const char *strata_name(int st) {
    switch (st) {
    case ST_LOADING:
        return "loading";
    case ST_UNLOADING:
        return "unloading";
    case ST_UNLOADED:
        return "unloaded";
    case ST_READY:
        return "ready";
    case ST_BUSY:
        return "busy";
    default:
        return "unknown";
    }
}

static int parse_strata_state(const char *s) {
    if (!s)
        return ST_UNKNOWN;
    if (strcmp(s, "ready") == 0)
        return ST_READY;
    if (strcmp(s, "busy") == 0)
        return ST_BUSY;
    if (strcmp(s, "unloaded") == 0)
        return ST_UNLOADED;
    if (strcmp(s, "loading") == 0)
        return ST_LOADING;
    if (strcmp(s, "unloading") == 0)
        return ST_UNLOADING;
    return ST_UNKNOWN;
}

static gboolean json_mib(json_object *o, const char *key, guint64 *out) {
    json_object *v = NULL;
    if (!json_object_object_get_ex(o, key, &v))
        return FALSE;
    if (json_object_is_type(v, json_type_int)) {
        gint64 x = json_object_get_int64(v);
        if (x < 0)
            return FALSE;
        *out = (guint64)x;
        return TRUE;
    }
    if (json_object_is_type(v, json_type_double)) {
        double d = json_object_get_double(v);
        if (!(d >= 0) || d > 1e15)
            return FALSE;
        *out = (guint64)d;
        return TRUE;
    }
    return FALSE;
}

static gboolean json_parse_bool(json_object *o, const char *key, gboolean *out) {
    json_object *v = NULL;
    if (!json_object_object_get_ex(o, key, &v))
        return FALSE;
    if (json_object_is_type(v, json_type_boolean)) {
        *out = json_object_get_boolean(v);
        return TRUE;
    }
    if (json_object_is_type(v, json_type_int)) {
        *out = json_object_get_int64(v) != 0;
        return TRUE;
    }
    return FALSE;
}

static gboolean parse_status(const char *body, struct snapshot *out) {
    json_object *root = json_tokener_parse(body);
    if (!root || !json_object_is_type(root, json_type_object)) {
        if (root)
            json_object_put(root);
        set_error(out->error, sizeof out->error, "invalid manager response");
        return FALSE;
    }
    guint64 total = 0, used = 0, reserve = 0, available = 0;
    gboolean paused = FALSE;
    if (!json_mib(root, "total_mib", &total) || !json_mib(root, "used_mib", &used) ||
        !json_mib(root, "committed_mib", &out->committed_mib) ||
        !json_mib(root, "reserve_mib", &reserve) ||
        !json_mib(root, "available_mib", &available) ||
        !json_parse_bool(root, "paused", &paused)) {
        json_object_put(root);
        set_error(out->error, sizeof out->error, "invalid manager status response");
        return FALSE;
    }
    int strata = ST_UNKNOWN;
    gboolean strata_active = FALSE;
    json_object *backends = NULL;
    if (json_object_object_get_ex(root, "backends", &backends)) {
        if (!json_object_is_type(backends, json_type_array)) {
            json_object_put(root);
            set_error(out->error, sizeof out->error, "invalid manager status response");
            return FALSE;
        }
        size_t n = json_object_array_length(backends);
        for (size_t i = 0; i < n; i++) {
            json_object *entry = json_object_array_get_idx(backends, i);
            if (!entry || !json_object_is_type(entry, json_type_object))
                continue;
            json_object *name = NULL;
            if (!json_object_object_get_ex(entry, "name", &name) ||
                !json_object_is_type(name, json_type_string))
                continue;
            if (strcmp(json_object_get_string(name), "strata") != 0)
                continue;
            out->has_strata = TRUE;
            json_object *sv = NULL;
            if (json_object_object_get_ex(entry, "state", &sv) &&
                json_object_is_type(sv, json_type_string))
                strata = parse_strata_state(json_object_get_string(sv));
            gboolean active = FALSE;
            if (json_parse_bool(entry, "active", &active))
                strata_active = active;
            break;
        }
    }
    json_object_put(root);
    out->total_mib = total;
    out->used_mib = used;
    out->reserve_mib = reserve;
    out->available_mib = available;
    out->paused = paused;
    out->strata = strata;
    out->strata_active = strata_active;
    out->valid = TRUE;
    out->error[0] = '\0';
    return TRUE;
}

static void fetch_status(struct snapshot *out) {
    memset(out, 0, sizeof *out);
    out->strata = ST_UNKNOWN;
    char keyerr[200] = "";
    char *key = load_manager_key(keyerr, sizeof keyerr);
    if (!key) {
        set_error(out->error, sizeof out->error, "%s", keyerr);
        return;
    }
    struct curl_slist *headers = make_headers(key, FALSE);
    wipe(key, strlen(key));
    g_free(key);
    CURL *h = curl_easy_init();
    if (!h || !headers) {
        set_error(out->error, sizeof out->error, "curl initialization failed");
        if (h)
            curl_easy_cleanup(h);
        free_headers(headers);
        return;
    }
    Response resp = {g_string_new(NULL), STATUS_BODY_MAX, FALSE};
    curl_base(h);
    curl_easy_setopt(h, CURLOPT_URL, MANAGER_STATUS_URL);
    curl_easy_setopt(h, CURLOPT_TIMEOUT_MS, STATUS_TIMEOUT_MS);
    curl_easy_setopt(h, CURLOPT_HTTPHEADER, headers);
    curl_easy_setopt(h, CURLOPT_WRITEFUNCTION, collect_cb);
    curl_easy_setopt(h, CURLOPT_WRITEDATA, &resp);
    CURLcode rc = curl_easy_perform(h);
    long code = 0;
    curl_easy_getinfo(h, CURLINFO_RESPONSE_CODE, &code);
    curl_easy_cleanup(h);
    free_headers(headers);

    if (rc != CURLE_OK) {
        if (resp.too_big)
            set_error(out->error, sizeof out->error, "response too large");
        else if (rc == CURLE_OPERATION_TIMEDOUT)
            set_error(out->error, sizeof out->error, "timed out");
        else if (rc == CURLE_COULDNT_CONNECT)
            set_error(out->error, sizeof out->error, "cannot connect to 127.0.0.1:8787");
        else
            set_error(out->error, sizeof out->error, "%s", curl_easy_strerror(rc));
    } else if (code != 200) {
        set_error(out->error, sizeof out->error, "manager HTTP %ld", code);
    } else {
        parse_status(resp.s->str, out);
    }
    g_string_free(resp.s, TRUE);
}

static gboolean http_action(const char *action, char *errbuf, size_t errlen) {
    char keyerr[200] = "";
    char *key = load_manager_key(keyerr, sizeof keyerr);
    if (!key) {
        set_error(errbuf, errlen, "%s", keyerr);
        return FALSE;
    }
    struct curl_slist *headers = make_headers(key, TRUE);
    wipe(key, strlen(key));
    g_free(key);
    CURL *h = curl_easy_init();
    if (!h || !headers) {
        set_error(errbuf, errlen, "curl initialization failed");
        if (h)
            curl_easy_cleanup(h);
        free_headers(headers);
        return FALSE;
    }
    char body[128];
    g_snprintf(body, sizeof body, "{\"action\":\"%s\",\"name\":\"strata\"}", action);
    curl_base(h);
    curl_easy_setopt(h, CURLOPT_URL, MANAGER_ACTION_URL);
    curl_easy_setopt(h, CURLOPT_TIMEOUT_MS, ACTION_TIMEOUT_MS);
    curl_easy_setopt(h, CURLOPT_HTTPHEADER, headers);
    curl_easy_setopt(h, CURLOPT_POST, 1L);
    curl_easy_setopt(h, CURLOPT_POSTFIELDS, body);
    curl_easy_setopt(h, CURLOPT_POSTFIELDSIZE, (long)strlen(body));
    curl_easy_setopt(h, CURLOPT_WRITEFUNCTION, discard_cb);
    CURLcode rc = curl_easy_perform(h);
    long code = 0;
    curl_easy_getinfo(h, CURLINFO_RESPONSE_CODE, &code);
    curl_easy_cleanup(h);
    free_headers(headers);

    if (rc != CURLE_OK) {
        if (rc == CURLE_OPERATION_TIMEDOUT)
            set_error(errbuf, errlen, "manager timeout");
        else if (rc == CURLE_COULDNT_CONNECT)
            set_error(errbuf, errlen, "manager unavailable");
        else
            set_error(errbuf, errlen, "network error: %s", curl_easy_strerror(rc));
        return FALSE;
    }
    if (code < 200 || code >= 300) {
        set_error(errbuf, errlen, "manager HTTP %ld", code);
        return FALSE;
    }
    return TRUE;
}

/* Desktop applications and parked RAM contexts are not GPU reservations. */
static int usage_layers(void) {
    if (!state.valid)
        return 0;
    if (!state.committed_mib)
        return 1;
    guint64 capacity = state.total_mib > state.reserve_mib
                           ? state.total_mib - state.reserve_mib : 0;
    return MAX(state.used_mib, state.committed_mib) >= capacity - capacity / 4 ? 3 : 2;
}

/* Static icon: three stacked layers, lit according to active VRAM usage. */
static GVariant *icon(void) {
    GVariantBuilder b;
    g_variant_builder_init(&b, G_VARIANT_TYPE(PIX));
    int layers = usage_layers();
    for (int n = 22; n <= 88; n *= 2) {
        cairo_surface_t *s = cairo_image_surface_create(CAIRO_FORMAT_ARGB32, n, n);
        if (cairo_surface_status(s) != CAIRO_STATUS_SUCCESS) {
            cairo_surface_destroy(s);
            continue;
        }
        cairo_t *c = cairo_create(s);
        cairo_scale(c, n / 24., n / 24.);
        for (int i = 0; i < 3; i++) {
            /* Cairo draws from the top; light the stack from the bottom. */
            if (i < 3 - layers)
                cairo_set_source_rgb(c, .48, .48, .48);
            else if (layers == 1)
                cairo_set_source_rgb(c, .16, .83, .32);
            else if (layers == 2)
                cairo_set_source_rgb(c, 1, .52, .06);
            else
                cairo_set_source_rgb(c, .98, .18, .18);
            int y = 6 + i * 5;
            cairo_move_to(c, 1, y);
            cairo_line_to(c, 12, y + 5);
            cairo_line_to(c, 23, y);
            if (!i)
                cairo_line_to(c, 12, 1);
            else {
                cairo_line_to(c, 23, y - 3);
                cairo_line_to(c, 12, y + 2);
                cairo_line_to(c, 1, y - 3);
            }
            cairo_close_path(c);
            cairo_fill(c);
        }
        cairo_destroy(c);
        cairo_surface_flush(s);
        const guint8 *data = cairo_image_surface_get_data(s);
        int stride = cairo_image_surface_get_stride(s);
        guint8 *out = g_malloc((gsize)n * n * 4);
        for (int y = 0; y < n; y++) {
            const guint32 *row = (const guint32 *)(data + (gsize)y * stride);
            for (int x = 0; x < n; x++) {
                guint32 px = GUINT32_TO_BE(row[x]);
                memcpy(out + ((gsize)y * n + x) * 4, &px, 4);
            }
        }
        g_variant_builder_add(&b, "(ii@ay)", n, n,
                              g_variant_new_fixed_array(G_VARIANT_TYPE_BYTE, out,
                                                         (gsize)n * n * 4, 1));
        g_free(out);
        cairo_surface_destroy(s);
    }
    return g_variant_builder_end(&b);
}

static GVariant *property(GDBusConnection *conn, const char *sender, const char *path,
                          const char *iface, const char *key, GError **err, gpointer data) {
    (void)conn;
    (void)sender;
    (void)path;
    (void)iface;
    (void)err;
    (void)data;
    if (!strcmp(key, "Category"))
        return g_variant_new_string("SystemServices");
    if (!strcmp(key, "Id"))
        return g_variant_new_string("ainode-tray");
    if (!strcmp(key, "Title"))
        return g_variant_new_string("AINode");
    if (!strcmp(key, "Status"))
        return g_variant_new_string("Active");
    if (!strcmp(key, "Menu"))
        return g_variant_new_object_path("/Menu");
    if (!strcmp(key, "ItemIsMenu"))
        return g_variant_new_boolean(TRUE);
    if (!strcmp(key, "IconPixmap"))
        return icon();
    if (!strcmp(key, "ToolTip"))
        return g_variant_new("(s@a(iiay)ss)", "", icon(), "AINode", tooltip_description);
    return g_variant_new_string("");
}

static void launch_executable(int kind);
static void open_dashboard(void);

static void set_enabled(int kind, gboolean enabled) {
    if (items[kind])
        dbusmenu_menuitem_property_set_bool(items[kind], "enabled", enabled);
}

static void update_menu_enabled(void) {
    gboolean manager = state.valid;
    gboolean strata_on = state.strata_active || state.strata == ST_READY ||
                         state.strata == ST_BUSY || state.strata == ST_LOADING ||
                         state.strata == ST_UNLOADING;
    gboolean active = state.committed_mib > 0;
    set_enabled(ITEM_START, cfg.start_ainode != NULL && !start_busy);
    set_enabled(ITEM_STOP, cfg.stop_ainode != NULL && !stop_busy);
    set_enabled(ITEM_LOAD, manager && state.has_strata && !state.paused && !(pending_mask & (1u << ITEM_LOAD)) &&
                               (state.strata == ST_UNLOADED || state.strata == ST_UNKNOWN));
    set_enabled(ITEM_UNLOAD, manager && !(pending_mask & (1u << ITEM_UNLOAD)) &&
                                 (state.strata == ST_READY || state.strata == ST_BUSY ||
                                  state.strata == ST_LOADING));
    set_enabled(ITEM_RELEASE, manager && !(pending_mask & (1u << ITEM_RELEASE)) &&
                                  (active || strata_on));
    set_enabled(ITEM_PAUSE, manager && !(pending_mask & (1u << ITEM_PAUSE)) && !state.paused);
    set_enabled(ITEM_RESUME, manager && !(pending_mask & (1u << ITEM_RESUME)) && state.paused);
    set_enabled(ITEM_DASHBOARD, cfg.dashboard_url != NULL);
}

static void refresh_ui(void) {
    update_menu_enabled();
    GString *desc = g_string_new("AINode");
    if (!state.valid) {
        g_string_append(desc, " · manager unavailable");
        if (state.error[0])
            g_string_append_printf(desc, " (%s)", state.error);
    } else {
        g_string_append_printf(desc,
                               " · VRAM %.1f / %.1f GiB (reserve %.1f, available %.1f) · "
                               "Strata: %s",
                               state.used_mib / 1024., state.total_mib / 1024.,
                               state.reserve_mib / 1024., state.available_mib / 1024.,
                               strata_name(state.strata));
        if (state.strata_active)
            g_string_append(desc, " (active)");
        if (state.paused)
            g_string_append(desc, " · Paused");
    }
    if (cfg.config_error[0])
        g_string_append_printf(desc, " · Config: %s", cfg.config_error);
    if (action_error[0])
        g_string_append_printf(desc, " · %s", action_error);
    g_snprintf(tooltip_description, sizeof tooltip_description, "%s", desc->str);
    g_string_free(desc, TRUE);

    static int last_icon_key = -1;
    static char last_tooltip[1024];
    int ik = usage_layers();
    if (!bus)
        return;
    gboolean force = last_icon_key == -1 && !last_tooltip[0];
    if (force || ik != last_icon_key) {
        last_icon_key = ik;
        g_dbus_connection_emit_signal(bus, NULL, PATH_ITEM, SNI, "NewIcon", NULL, NULL);
    }
    if (strcmp(tooltip_description, last_tooltip) != 0) {
        g_snprintf(last_tooltip, sizeof last_tooltip, "%s", tooltip_description);
        g_dbus_connection_emit_signal(bus, NULL, PATH_ITEM, SNI, "NewToolTip", NULL, NULL);
    }

}

static void request_refresh(void) {
    g_mutex_lock(&refresh_lock);
    refresh_pending = TRUE;
    g_cond_signal(&refresh_cond);
    g_mutex_unlock(&refresh_lock);
}

static gboolean apply_status(gpointer data) {
    struct snapshot *s = data;
    state = *s;
    g_free(s);
    refresh_ui();
    return G_SOURCE_REMOVE;
}

static gpointer poll_thread(gpointer unused) {
    (void)unused;
    for (;;) {
        struct snapshot snap;
        fetch_status(&snap);
        struct snapshot *copy = g_new(struct snapshot, 1);
        *copy = snap;
        g_idle_add(apply_status, copy);

        gint64 deadline = g_get_monotonic_time() + POLL_INTERVAL_US;
        g_mutex_lock(&refresh_lock);
        while (!refresh_pending) {
            if (!g_cond_wait_until(&refresh_cond, &refresh_lock, deadline))
                break;
        }
        refresh_pending = FALSE;
        g_mutex_unlock(&refresh_lock);
    }
    return NULL;
}

static const char *action_for_kind(int kind) {
    switch (kind) {
    case ITEM_LOAD:
        return "load";
    case ITEM_UNLOAD:
        return "unload";
    case ITEM_RELEASE:
        return "release";
    case ITEM_PAUSE:
        return "pause";
    case ITEM_RESUME:
        return "resume";
    default:
        return NULL;
    }
}

typedef struct {
    int kind;
    gboolean ok;
    char error[200];
} ApiResult;

static gboolean api_done(gpointer data) {
    ApiResult *res = data;
    pending_mask &= ~(1u << res->kind);
    if (res->ok) {
        action_error[0] = '\0';
    } else {
        set_action_error("%s failed: %s", labels[res->kind],
                         res->error[0] ? res->error : "unknown error");
    }
    g_free(res);
    refresh_ui();
    return G_SOURCE_REMOVE;
}

typedef struct {
    int kind;
} ApiJob;

static gpointer api_thread(gpointer data) {
    ApiJob *job = data;
    const char *action = action_for_kind(job->kind);
    char err[200] = "";
    gboolean ok = action && http_action(action, err, sizeof err);
    if (!ok && !err[0])
        set_error(err, sizeof err, "invalid action");
    ApiResult *res = g_new0(ApiResult, 1);
    res->kind = job->kind;
    res->ok = ok;
    if (!ok)
        g_strlcpy(res->error, err, sizeof res->error);
    g_idle_add(api_done, res);
    if (ok)
        request_refresh();
    g_free(job);
    return NULL;
}

static void script_done(GObject *source, GAsyncResult *res, gpointer data) {
    int kind = GPOINTER_TO_INT(data);
    GSubprocess *proc = G_SUBPROCESS(source);
    GError *err = NULL;
    gboolean ok = g_subprocess_wait_check_finish(proc, res, &err);
    if (kind == ITEM_START)
        start_busy = FALSE;
    else
        stop_busy = FALSE;
    if (ok) {
        action_error[0] = '\0';
    } else if (g_subprocess_get_if_exited(proc)) {
        set_action_error("%s failed (exit %d)", labels[kind],
                         g_subprocess_get_exit_status(proc));
    } else {
        set_action_error("%s failed", labels[kind]);
    }
    g_clear_error(&err);
    g_object_unref(proc);
    refresh_ui();
    request_refresh();
}

static void launch_executable(int kind) {
    const char *path = kind == ITEM_START ? cfg.start_ainode : cfg.stop_ainode;
    if (!path)
        return;
    if (!valid_executable(path)) {
        set_action_error("%s failed: executable is not available", labels[kind]);
        refresh_ui();
        return;
    }
    GError *err = NULL;
    GSubprocess *proc = g_subprocess_new(
        G_SUBPROCESS_FLAGS_STDOUT_SILENCE | G_SUBPROCESS_FLAGS_STDERR_SILENCE, &err,
        path, NULL);
    if (!proc) {
        set_action_error("%s failed: %s", labels[kind],
                         err ? err->message : "could not start executable");
        g_clear_error(&err);
        refresh_ui();
        return;
    }
    if (kind == ITEM_START)
        start_busy = TRUE;
    else
        stop_busy = TRUE;
    update_menu_enabled();
    g_subprocess_wait_check_async(proc, NULL, script_done, GINT_TO_POINTER(kind));
}

static void dashboard_done(GObject *source, GAsyncResult *res, gpointer data) {
    (void)source;
    (void)data;
    GError *err = NULL;
    if (!g_app_info_launch_default_for_uri_finish(res, &err)) {
        set_action_error("Open Dashboard failed");
        g_clear_error(&err);
    } else {
        action_error[0] = '\0';
    }
    refresh_ui();
}

static void open_dashboard(void) {
    if (!cfg.dashboard_url)
        return;
    g_app_info_launch_default_for_uri_async(cfg.dashboard_url, NULL, NULL, dashboard_done,
                                             NULL);
}

static void on_item_activated(DbusmenuMenuitem *item, guint time, gpointer data) {
    (void)time;
    int kind = GPOINTER_TO_INT(data);
    if (!dbusmenu_menuitem_property_get_bool(item, "enabled"))
        return;
    if (kind == ITEM_START || kind == ITEM_STOP) {
        launch_executable(kind);
    } else if (kind == ITEM_DASHBOARD) {
        open_dashboard();
    } else if (kind >= 0 && kind < ITEM_COUNT) {
        if (!action_for_kind(kind) || (pending_mask & (1u << kind)))
            return;
        pending_mask |= 1u << kind;
        update_menu_enabled();
        ApiJob *job = g_new0(ApiJob, 1);
        job->kind = kind;
        g_thread_unref(g_thread_new("api-action", api_thread, job));
    }
}

static void add_menu_item(DbusmenuMenuitem *root, int kind) {
    items[kind] = dbusmenu_menuitem_new();
    dbusmenu_menuitem_property_set(items[kind], "label", labels[kind]);
    g_signal_connect(items[kind], "item-activated", G_CALLBACK(on_item_activated),
                     GINT_TO_POINTER(kind));
    dbusmenu_menuitem_child_append(root, items[kind]);
}

static void add_separator(DbusmenuMenuitem *root) {
    DbusmenuMenuitem *sep = dbusmenu_menuitem_new();
    dbusmenu_menuitem_property_set(sep, "type", "separator");
    dbusmenu_menuitem_property_set_bool(sep, "enabled", FALSE);
    dbusmenu_menuitem_child_append(root, sep);
}

static void register_item(GDBusConnection *conn, const char *name, const char *owner,
                          gpointer data) {
    (void)owner;
    (void)data;
    g_dbus_connection_call(conn, name, "/StatusNotifierWatcher", WATCHER,
                           "RegisterStatusNotifierItem", g_variant_new("(s)", PATH_ITEM), NULL,
                           G_DBUS_CALL_FLAGS_NONE, -1, NULL, NULL, NULL);
}

int main(void) {
    curl_global_init(CURL_GLOBAL_DEFAULT);
    load_config();
    memset(&state, 0, sizeof state);
    state.strata = ST_UNKNOWN;

    bus = g_bus_get_sync(G_BUS_TYPE_SESSION, NULL, NULL);
    if (!bus) {
        g_printerr("ainode-tray: cannot connect to the session bus\n");
        return 1;
    }
    GDBusNodeInfo *info = g_dbus_node_info_new_for_xml(xml, NULL);
    static const GDBusInterfaceVTable vtable = {.get_property = property};
    if (!info || !g_dbus_connection_register_object(bus, PATH_ITEM, info->interfaces[0],
                                                    &vtable, NULL, NULL, NULL)) {
        g_printerr("ainode-tray: cannot register StatusNotifierItem\n");
        return 1;
    }
    DbusmenuServer *menu = dbusmenu_server_new("/Menu");
    DbusmenuMenuitem *root = dbusmenu_menuitem_new();
    add_menu_item(root, ITEM_START);
    add_menu_item(root, ITEM_STOP);
    add_separator(root);
    add_menu_item(root, ITEM_LOAD);
    add_menu_item(root, ITEM_UNLOAD);
    add_menu_item(root, ITEM_RELEASE);
    add_menu_item(root, ITEM_PAUSE);
    add_menu_item(root, ITEM_RESUME);
    add_separator(root);
    add_menu_item(root, ITEM_DASHBOARD);
    dbusmenu_server_set_root(menu, root);

    refresh_ui();
    g_bus_watch_name_on_connection(bus, WATCHER, G_BUS_NAME_WATCHER_FLAGS_NONE, register_item,
                                   NULL, NULL, NULL);
    g_thread_unref(g_thread_new("status", poll_thread, NULL));
    g_main_loop_run(g_main_loop_new(NULL, FALSE));
    return 0;
}
