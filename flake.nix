{
  description = "draft-deploy - Draftea deploy CLI for Lambda functions";

  # This flake only exposes the package. Day-to-day development uses devenv
  # (devenv.nix / devenv.yaml). backend-ci consumes `packages.default` as a
  # flake input, the same way it consumes `draft`, so the CLI is available in
  # its `ci-deploy` shell; `api` can do the same from devenv.yaml.
  inputs = {
    nixpkgs.url = "github:nixos/nixpkgs?ref=nixos-unstable";
    # nixpkgs 26.11 dropped x86_64-darwin; keep the Intel macOS package
    # available from the last branch that supports it.
    nixpkgs-darwin.url = "github:nixos/nixpkgs/nixpkgs-26.05-darwin";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs =
    {
      self,
      nixpkgs,
      nixpkgs-darwin,
      flake-utils,
    }:
    flake-utils.lib.eachSystem
      [
        "aarch64-darwin"
        "aarch64-linux"
        "x86_64-darwin"
        "x86_64-linux"
      ]
      (
        system:
        let
          pkgs =
            if system == "x86_64-darwin" then
              nixpkgs-darwin.legacyPackages.${system}
            else
              nixpkgs.legacyPackages.${system};
          # Kept in sync with .cz.toml by update-nix-hashes.sh after each release.
          draftDeployVersion = "0.17.2";

          # The release ships these prebuilt binaries; do not compile the CLI from
          # source. The hashes come from the release's checksums.txt.
          sources = {
            "aarch64-darwin" = {
              suffix = "darwin_arm64";
              hash = "sha256-jz7aujcCjLljOqWAkbrsHwQfKZFGi25oR1D2r7iU2iQ=";
            };
            "x86_64-darwin" = {
              suffix = "darwin_amd64";
              hash = "sha256-JAd97Qz4LktOkU0DcBfLLSBo5F1qyiuYQ2WRq5LCD24=";
            };
            "aarch64-linux" = {
              suffix = "linux_arm64";
              hash = "sha256-F1m8JuOXLBddkZFtu1DIqv4CcidWcQuu2cvraIGsGos=";
            };
            "x86_64-linux" = {
              suffix = "linux_amd64";
              hash = "sha256-tZd7hMfWSaWrAEae081CN3pwgYrXia1fbyza47bsp08=";
            };
          };

          source = sources.${system} or (throw "Unsupported system: ${system}");
        in
        {
          packages.default = pkgs.stdenvNoCC.mkDerivation {
            pname = "draft-deploy";
            version = draftDeployVersion;

            src = pkgs.fetchurl {
              url = "https://github.com/Drafteame/draft-deploy/releases/download/v${draftDeployVersion}/draft-deploy_${source.suffix}_${draftDeployVersion}.tar.gz";
              inherit (source) hash;
            };

            # The tarball is flat: CHANGELOG.md and the binary.
            sourceRoot = ".";

            dontConfigure = true;
            dontBuild = true;

            installPhase = ''
              runHook preInstall

              install -Dm755 draft-deploy $out/bin/draft-deploy

              runHook postInstall
            '';

            meta = with pkgs.lib; {
              description = "Deploys Draftea Lambda services from their PKL configuration";
              homepage = "https://github.com/Drafteame/draft-deploy";
              platforms = builtins.attrNames sources;
              mainProgram = "draft-deploy";
            };
          };

          apps.default = flake-utils.lib.mkApp {
            drv = self.packages.${system}.default;
          };
        }
      );
}
