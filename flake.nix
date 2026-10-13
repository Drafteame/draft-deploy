{
  description = "draft-deploy - Draftea deploy CLI for Lambda functions";

  # This flake only exposes the package. Day-to-day development uses devenv
  # (devenv.nix / devenv.yaml). backend-ci consumes `packages.default` as a
  # flake input, the same way it consumes `draft`, so the CLI is available in
  # its `ci-deploy` shell; `api` can do the same from devenv.yaml.
  inputs = {
    nixpkgs.url = "github:nixos/nixpkgs?ref=nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs =
    {
      self,
      nixpkgs,
      flake-utils,
    }:
    flake-utils.lib.eachDefaultSystem (
      system:
      let
        pkgs = nixpkgs.legacyPackages.${system};
        # Kept in sync with .cz.toml by update-nix-hashes.sh during release.
        draftDeployVersion = "0.2.3";
      in
      {
        packages.default = pkgs.buildGoModule {
          pname = "draft-deploy";
          version = draftDeployVersion;

          src = ./.;
          subPackages = [ "." ];

          ldflags = [
            "-s"
            "-w"
            "-X 'github.com/Drafteame/draft-deploy/cmd/commands.Version=nix-v${draftDeployVersion}'"
          ];

          env.CGO_ENABLED = false;

          # Recomputed by update-nix-hashes.sh on every release.
          vendorHash = "sha256-7u1rN6U272EqT4Jb4bbEwLFs6EmH7G6A/Z77ffhj4kQ=";

          meta = {
            description = "Deploys Draftea Lambda services from their PKL configuration";
            homepage = "https://github.com/Drafteame/draft-deploy";
            mainProgram = "draft-deploy";
          };
        };

        apps.default = flake-utils.lib.mkApp {
          drv = self.packages.${system}.default;
        };
      }
    );
}
