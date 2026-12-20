PKGS = gio-2.0 dbusmenu-glib-0.4 json-c libcurl cairo
CFLAGS ?= -O2 -Wall -Wextra

ainode-tray: tray.c
	$(CC) $(CPPFLAGS) $(CFLAGS) -o $@ $< $$(pkg-config --cflags --libs $(PKGS)) $(LDFLAGS)

test:
	$(CC) $(CPPFLAGS) -O2 -Wall -Wextra -Werror -Wpedantic -o ainode-tray.test test.c $$(pkg-config --cflags --libs $(PKGS)) $(LDFLAGS)
	./ainode-tray.test
	rm -f ainode-tray.test

clean:
	rm -f ainode-tray ainode-tray.test

.PHONY: test clean
