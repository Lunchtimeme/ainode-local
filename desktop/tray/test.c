#define main tray_main
#include "tray.c"
#undef main

/* Sample the centre of each slab in the 88 px StatusNotifierItem pixmap. */
static void check_icon(const char *expected) {
    GVariant *icons = g_variant_ref_sink(icon()), *bytes;
    gint w, h;
    g_variant_get_child(icons, 2, "(ii@ay)", &w, &h, &bytes);
    const guint8 *data = g_variant_get_data(bytes);
    for (int i = 0; i < 3; i++) {
        const guint8 *p = data + 4 * ((i ? (9 + i * 5) : 6) * h / 24 * w + w / 2);
        g_assert_cmpint(p[0], ==, 255);
        char color = p[1] == p[2] && p[2] == p[3] ? '-' :
                     p[2] > p[1] ? 'G' : p[2] > 100 ? 'O' : 'R';
        g_assert_cmpint(color, ==, expected[i]);
    }
    g_variant_unref(bytes);
    g_variant_unref(icons);
}

int main(void) {
    check_icon("---");
    g_assert_true(parse_status("{\"total_mib\":16000,\"used_mib\":3000,\"reserve_mib\":1000,"
                               "\"available_mib\":12000,\"paused\":false,\"committed_mib\":0,"
                               "\"parked_mib\":8192}", &state));
    check_icon("--G");
    state.committed_mib = 6000;
    check_icon("-OO");
    state.paused = TRUE;
    check_icon("-OO");
    state.committed_mib = 11250;
    check_icon("RRR");
    state.committed_mib = 6000;
    state.used_mib = 12000;
    check_icon("RRR");
    state.committed_mib = 0;
    check_icon("--G");
    return 0;
}
