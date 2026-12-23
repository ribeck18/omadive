VERSION ?= 0.2.0
DIST    := packaging/omadive-$(VERSION).tar.gz

.PHONY: build dist pkg clean

build:
	CGO_ENABLED=1 go build -trimpath -buildmode=pie -o omadive ./cmd/omadive

# Source tarball for packaging/PKGBUILD. Takes the working tree (tracked and
# untracked files that .gitignore doesn't exclude), so uncommitted changes are
# packaged too; `git archive` would only see the last commit.
dist:
	@set -e; \
	git ls-files -z --cached --others --exclude-standard \
	  | tr '\0' '\n' \
	  | grep -v -E '^packaging/(src|pkg|gopath)/|^packaging/.*\.(tar\.gz|tar\.zst|log)$$|^omadive$$' \
	  | while IFS= read -r f; do [ -e "$$f" ] && printf '%s\n' "$$f"; done \
	  | tar -czf $(DIST) --transform 's,^,omadive-$(VERSION)/,' -T -; \
	echo "wrote $(DIST)"

pkg: dist
	cd packaging && makepkg -f

clean:
	rm -f omadive packaging/omadive-*.tar.gz
	rm -rf packaging/src packaging/pkg packaging/gopath
