# Proto companion image, built from Nix.
#
# Replaces the hand-rolled multi-stage Dockerfile. Key advantages:
#
#   - Reproducible: Nix pins every transitive dependency by content
#     hash via flake.lock. Two builds from the same commit produce
#     bit-identical images. The Dockerfile pinned `golang:1.27-alpine`
#     and `apk add` package versions on a best-effort basis only.
#
#   - Layered cache: dockerTools.streamLayeredImage produces an image
#     where each store path is its own layer. Bumping one tool (say,
#     buf) doesn't invalidate the layers for protoc, gofmt, swagger,
#     etc. — registry pull deltas are typically a single layer rather
#     than the full image.
#
#   - One source of truth: the dev shell agents use locally and the
#     OCI image they push are the same package set, by construction.
#     No more drift between "works on my machine" (Dockerfile) and
#     "tools the agent flake exposes."
#
# Build:
#   nix build .#dockerImage
#   nix run .#streamDockerImage | docker load
#
# On macOS, building Linux images requires nix-darwin's linux-builder
# (declarative cross-builder) or an OrbStack/Lima Linux VM. Pure
# x86_64-darwin can't produce a linux/amd64 OCI image directly.
#
# Image targets the same tag the existing companion expects:
# ghcr.io/codefly-dev/proto:<version-from-info.codefly.yaml>.
{
  description = "codefly proto companion image — built from Nix";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachSystem [ "x86_64-linux" "aarch64-linux" ] (system:
      let
        pkgs = import nixpkgs { inherit system; };

        # protoc-gen-es must match the @bufbuild/protobuf runtime version
        # consumers pin (currently 2.11.0). nixpkgs ships a different
        # version, so build it from the pinned protobuf-es source rather
        # than taking pkgs.protoc-gen-es: a companion es that diverges from
        # a repo's pinned runtime makes every committed *_pb.ts drift on
        # sync-drift. Keep in lockstep with the Dockerfile pin and the
        # runtime — see issue #83.
        protocGenEsVersion = "2.11.0";
        protoc-gen-es = pkgs.buildNpmPackage {
          pname = "protoc-gen-es";
          version = protocGenEsVersion;
          src = pkgs.fetchFromGitHub {
            owner = "bufbuild";
            repo = "protobuf-es";
            rev = "v${protocGenEsVersion}";
            hash = "sha256-iOzqBzeABRFH0KExn2ZHy6h7iiki0Ze93VpooW0MtK4=";
          };
          npmDepsHash = "sha256-vCOlDuvcHju9T9uDve9/MgID5cELL+vNRG6PxfyaAvA=";
          npmWorkspace = "packages/protoc-gen-es";
          preBuild = ''
            npm run --workspace=packages/protobuf build
            npm run --workspace=packages/protoplugin build
          '';
          # buf's workspace layout leaves dangling node_modules symlinks
          # into unbuilt sibling packages; deref the ones the plugin needs
          # so the output has no broken links.
          postInstall = ''
            rm -rf $out/lib/node_modules/protobuf-es/node_modules/ts4.*
            cp -rL node_modules/ts4.* $out/lib/node_modules/protobuf-es/node_modules/

            rm -rf $out/lib/node_modules/protobuf-es/node_modules/ts5.*
            cp -rL node_modules/ts5.* $out/lib/node_modules/protobuf-es/node_modules/

            rm -rf $out/lib/node_modules/protobuf-es/node_modules/upstream-protobuf
            cp -rL node_modules/upstream-protobuf $out/lib/node_modules/protobuf-es/node_modules/

            rm -rf $out/lib/node_modules/protobuf-es/node_modules/@bufbuild
            cp -rL node_modules/@bufbuild $out/lib/node_modules/protobuf-es/node_modules/
          '';
          dontStrip = true;
          meta.mainProgram = "protoc-gen-es";
        };

        # The compiler's embedded WKTs must match the Go runtime, just as in
        # the Dockerfile and Makefile. The locked nixpkgs buf is older; override
        # only this package rather than moving every tool in the companion.
        pinnedBuf = (pkgs.buf.override {
          # buf 1.73 requires Go >= 1.26.7; nixpkgs' default builder is 1.26.5.
          buildGoModule = pkgs.buildGo127Module;
        }).overrideAttrs (finalAttrs: _: {
          version = "1.73.0";
          src = pkgs.fetchFromGitHub {
            owner = "bufbuild";
            repo = "buf";
            tag = "v${finalAttrs.version}";
            hash = "sha256-L4d37MQL2pVpt8nV8lxWlUYqxCAkl9KRz2hmJNuOu+o=";
          };
          vendorHash = "sha256-3ijHv25dS62wzqw+yPxlsZ34GALNIf3Azdjm9hVenW8=";
        });

        # The other two TypeScript generators — openapi-typescript and
        # swagger2openapi — pinned by ./ts-generators (package.json +
        # package-lock.json) and built with buildNpmPackage, the
        # reproducible equivalent of the Dockerfile's `npm install -g`.
        # Without this the flake would fall back to an unpinned runtime
        # `npx`, so the Nix and Docker images could ship different
        # versions. (protoc-gen-es is pinned separately, above.) Bump these
        # via ts-generators/package.json, then refresh package-lock.json
        # and npmDepsHash.
        tsGenerators = pkgs.buildNpmPackage {
          pname = "proto-ts-generators";
          version = "0.0.0";
          src = ./ts-generators;
          npmDepsHash = "sha256-XHyQfAPuMgy02gYhvk8stN7AQd1ByCZF0quyZ563bDA=";
          # Prebuilt CLI tools — nothing to compile.
          dontNpmBuild = true;
          # Expose the two generator CLIs on $out/bin so buf's
          # `local: <plugin>` lookups find them on PATH, exactly like the
          # Dockerfile's global install. buildNpmPackage's patchShebangs
          # rewrites their `#!/usr/bin/env node` to an absolute nixpkgs
          # nodejs store path, so they are self-contained — they do NOT run
          # on the nodejs_22 added to protoTools below.
          postInstall = ''
            mkdir -p $out/bin
            binDir=$out/lib/node_modules/proto-ts-generators/node_modules/.bin
            for cli in openapi-typescript swagger2openapi; do
              ln -s "$binDir/$cli" "$out/bin/$cli"
            done
          '';
        };

        # Facade plugins (Python/Go/TS) + the descriptor-set option stripper.
        # These mirror the Dockerfile's facade install. Both are built without a
        # precomputed Nix content hash so the flake needs no manual hash step:
        # the Go plugin vendors its deps (vendorHash = null reads facades/go/
        # vendor), and the TS plugin's node_modules come from its committed
        # package-lock.json via importNpmLock (which reads the lockfile's own
        # integrity hashes).
        facadeGo = pkgs.buildGoModule {
          pname = "protoc-gen-codefly-facade-go";
          inherit version;
          src = ./facades/go;
          vendorHash = null;
          meta.mainProgram = "protoc-gen-codefly-facade-go";
        };

        facadeTs = pkgs.buildNpmPackage {
          pname = "protoc-gen-codefly-facade-ts";
          version = "0.0.13";
          src = ./facades/ts;
          npmDeps = pkgs.importNpmLock { npmRoot = ./facades/ts; };
          npmConfigHook = pkgs.importNpmLock.npmConfigHook;
          dontNpmBuild = true;
          postInstall = ''
            mkdir -p $out/bin
            ln -s "$out/lib/node_modules/@codefly-dev/protoc-gen-codefly-facade-ts/protoc-gen-codefly-facade-ts.js" \
              "$out/bin/protoc-gen-codefly-facade-ts"
          '';
        };

        facadePython =
          let py = pkgs.python3.withPackages (ps: [ ps.protobuf ps.grpcio-tools ]);
          in pkgs.stdenv.mkDerivation {
            name = "codefly-facade-python";
            src = ./facades/python;
            dontBuild = true;
            installPhase = ''
              mkdir -p $out/libexec $out/bin
              cp $src/protoc_gen_codefly_python.py $src/protoc_gen_codefly_facade_python.py $src/strip_custom_options.py $out/libexec/
              cat > $out/bin/protoc-gen-codefly-python <<EOF
              #!/bin/sh
              exec ${py}/bin/python $out/libexec/protoc_gen_codefly_python.py "\$@"
              EOF
              cat > $out/bin/protoc-gen-codefly-facade-python <<EOF
              #!/bin/sh
              exec ${py}/bin/python $out/libexec/protoc_gen_codefly_facade_python.py "\$@"
              EOF
              cat > $out/bin/codefly-proto-strip-options <<EOF
              #!/bin/sh
              exec ${py}/bin/python $out/libexec/strip_custom_options.py "\$@"
              EOF
              chmod +x $out/bin/protoc-gen-codefly-python $out/bin/protoc-gen-codefly-facade-python $out/bin/codefly-proto-strip-options
              ln -s protoc-gen-codefly-facade-python $out/bin/protoc-gen-solution_facade
            '';
          };

        # ConnectRPC for Python's generator (protoc-gen-connectrpc): the
        # service base class, its ASGI/WSGI applications and the typed clients.
        # The same four pure wheels the Dockerfile installs into /venv-connect,
        # by URL and content hash: code generation imports these and nothing
        # else, so connectrpc's runtime dependencies (pyqwest, a Rust HTTP
        # client) are neither built nor checked. Pinned with the connectrpc
        # runtime its consumers pin.
        protocGenConnectrpcVersion = "0.14.0";
        connectWheel = { pname, version, url, hash }:
          pkgs.python3.pkgs.buildPythonPackage {
            inherit pname version;
            format = "wheel";
            src = pkgs.fetchurl { inherit url hash; };
            dontCheckRuntimeDeps = true;
          };
        connectGenerator = pkgs.python3.withPackages (_: [
          (connectWheel {
            pname = "protoc-gen-connectrpc";
            version = protocGenConnectrpcVersion;
            url = "https://files.pythonhosted.org/packages/45/10/c21e29086f447ea55e35925e8580369a42d2ab775a8f3d68c101a7716b66/protoc_gen_connectrpc-0.14.0-py3-none-any.whl";
            hash = "sha256-fHJ/FfaQQOVLMMA9xZ06RsRO03vMSP4xl/r5MzvJdfI=";
          })
          (connectWheel {
            pname = "connectrpc";
            version = protocGenConnectrpcVersion;
            url = "https://files.pythonhosted.org/packages/10/82/95f3096a717791d05a38ec703ce7ec2fd5d272fd7d9d9396018cf8397459/connectrpc-0.14.0-py3-none-any.whl";
            hash = "sha256-7iU/9DDztGGSyvGP5O+DedvEEXXlKHGrofXmpQsxtfQ=";
          })
          (connectWheel {
            pname = "protobuf-py-pure";
            version = "0.7.0";
            url = "https://files.pythonhosted.org/packages/f9/58/fa940f26fb1a01d85ccf1aac5193751b8507e2648a30936b5e99f605679a/protobuf_py_pure-0.7.0-py3-none-any.whl";
            hash = "sha256-mHGmCAB3jkBtE3i1idLdU9p8E81kTRb2RE1SFEPJlWU=";
          })
          (connectWheel {
            pname = "typing-extensions";
            version = "4.16.0";
            url = "https://files.pythonhosted.org/packages/49/d3/b8441a820a491ddfc024b0b0cf0393375b75ea13866d9c66727e54c2fc80/typing_extensions-4.16.0-py3-none-any.whl";
            hash = "sha256-SByqSBN06BPBsXatoU6X8fZ6RTnOnP6z81DXjWNwwug=";
          })
        ]);
        protocGenConnectrpc = pkgs.writeShellScriptBin "protoc-gen-connectrpc" ''
          exec ${connectGenerator}/bin/python -c 'import sys; from protoc_gen_connectrpc import main; sys.exit(main())' "$@"
        '';

        # goimports is the formatting pass every consumer's committed Go
        # bindings carry: the stdlib import group split off, an alias where a
        # package's name is not its path's last element. The companion runs it
        # after buf so its output IS the committed shape. Pinned explicitly, as
        # buf is above: nixpkgs' gotools moves with the channel, and a formatter
        # that moves moves every consumer's checked-in tree.
        goimportsVersion = "0.50.0";
        pinnedGoimports = (pkgs.gotools.override {
          buildGoModule = pkgs.buildGo127Module;
        }).overrideAttrs (finalAttrs: _: {
          version = goimportsVersion;
          src = pkgs.fetchFromGitHub {
            owner = "golang";
            repo = "tools";
            tag = "v${finalAttrs.version}";
            hash = "sha256-lly/LbIt9u+aQpnymLLidu8SNH631z+8GcMRR7+daZI=";
          };
          vendorHash = "sha256-Mxxl+D31WjPVU8EsI3N+sy7T62UksEzL/8OzdJYRkes=";
        });

        # Tools the proto companion exposes at runtime. Same set as
        # the Dockerfile installs — only the source-of-pinning differs
        # (apk → nixpkgs).
        protoTools = with pkgs; [
          # Core build chain
          pinnedBuf
          protobuf
          # The formatting pass generation ends with; see pinnedGoimports.
          pinnedGoimports
          # gRPC-Gateway plugins (built into nixpkgs as separate
          # packages; the Dockerfile builds these from source via
          # `go install`).
          protoc-gen-go
          protoc-gen-go-grpc
          # grpc-gateway ships both protoc-gen-grpc-gateway and
          # protoc-gen-openapiv2 binaries; there are no separate
          # top-level attrs for them (referencing them directly is an
          # `undefined variable` — it broke flake evaluation).
          grpc-gateway
          protoc-gen-connect-go
          # Swagger client generator — needs `go` in PATH at runtime
          # to format its output, hence go below.
          go-swagger
          # Bring `go`/`gofmt` for swagger's source formatter. Pinned to
          # go_1_27 to match the rest of the ecosystem (nixpkgs' default
          # `go` still resolves to 1.26.x); only swagger's gofmt uses it.
          go_1_27
          # Python grpcio-tools — for grpc_python_plugin et al.
          (python3.withPackages (ps: with ps; [ grpcio-tools ]))
          # protoc-gen-es, version-pinned to the ecosystem runtime (built
          # above from source, not pkgs.protoc-gen-es).
          protoc-gen-es
          # openapi-typescript, swagger2openapi — version-pinned via
          # ./ts-generators (see tsGenerators above).
          tsGenerators
          # General-purpose node/npm/npx on PATH for ad-hoc use. The pinned
          # generator CLIs do NOT depend on this — they carry their own
          # node via patchShebangs (tsGenerators) or a from-source build
          # (protoc-gen-es).
          nodejs_22
          # Shell + coreutils so `bash -c '...'` style invocations
          # from the codefly host work inside the container.
          bash
          coreutils
          # Gateway-bound client facade plugins + the descriptor-set option
          # stripper, mirroring the Dockerfile's facade install.
          facadeGo
          facadeTs
          facadePython
          # ConnectRPC for Python's generator; see protocGenConnectrpc.
          protocGenConnectrpc
        ];

        # Read version from companion's info.codefly.yaml so the
        # image tag stays in sync with the existing version-bump
        # workflow. flake-utils doesn't help with file-relative reads;
        # we hardcode the path.
        version = builtins.head (
          builtins.match "version: ([^\n]+).*"
            (builtins.readFile ./info.codefly.yaml));

        dockerImage = pkgs.dockerTools.buildLayeredImage {
          name = "ghcr.io/codefly-dev/proto";
          tag = version;

          contents = protoTools;

          config = {
            WorkingDir = "/workspace";
            Env = [
              # /workspace is where the codefly host bind-mounts the
              # source tree.
              "PATH=/bin:/usr/bin"
              "HOME=/tmp"
            ];
            # No CMD — the codefly host always runs an explicit
            # command via NewProcess. ENTRYPOINT-less is right.
          };
        };

        # Stream variant: doesn't write the OCI tarball to the Nix
        # store, pipes to stdout instead. Major IO/disk win for
        # large images on the build machine.
        streamDockerImage = pkgs.dockerTools.streamLayeredImage {
          name = "ghcr.io/codefly-dev/proto";
          tag = version;
          contents = protoTools;
          config = {
            WorkingDir = "/workspace";
            Env = [
              "PATH=/bin:/usr/bin"
              "HOME=/tmp"
            ];
          };
        };
      in {
        packages = {
          default = dockerImage;
          inherit dockerImage streamDockerImage;
          buf = pinnedBuf;
          goimports = pinnedGoimports;
        };

        # Dev shell agents use to run buf etc. interactively. Same
        # package set as the image — no drift.
        devShells.default = pkgs.mkShell {
          packages = protoTools;
        };
      });
}
