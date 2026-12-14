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
          draftDeployVersion = "0.16.0";

          # The release ships these prebuilt binaries; do not compile the CLI from
          # source. The hashes come from the release's checksums.txt.
          sources = {
            "aarch64-darwin" = {
              suffix = "darwin_arm64";
              hash = "sha256-UaXVCTxlNi+1WpeeOuYpEQX34e7Md37xRYk32PYNxo4=";
            };
            "x86_64-darwin" = {
              suffix = "darwin_amd64";
              hash = "sha256-PGwuYX4GxBRh6jBFBORb+MvA2bBYc1t3BrmmSfUg+68=";
            };
            "aarch64-linux" = {
              suffix = "linux_arm64";
              hash = "sha256-yT5i1ZU4EW1qT3ULTpaBIHAXGw8BuT1QAi4JzriQyK4=";
            };
            "x86_64-linux" = {
              suffix = "linux_amd64";
              hash = "sha256-+eEQd+YccbB8PvhZjwlLhaNDsfm6JpdjYJiBk9meKeM=";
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
