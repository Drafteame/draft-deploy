{ pkgs, inputs, ... }:

let
  system = pkgs.stdenv.system;
  draftea = inputs.draftea-pkgs.packages.${system};
in
{
  env = {
    CGO_ENABLED = "0";
    GOPRIVATE = "github.com/Drafteame";
  };

  packages = [
    draftea.go
    draftea.pkl
    pkgs.awscli2
  ];

  enterShell = ''
    export GOROOT="${draftea.go}/share/go"
  '';
}
