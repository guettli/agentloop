{
  description = "AgentLoop environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    flake-utils.url = "github:numtide/flake-utils";
    # forge is not a flake; we build its CLI from source below.
    forge = {
      url = "github:git-pkgs/forge";
      flake = false;
    };
  };

  outputs = { self, nixpkgs, flake-utils, forge }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = nixpkgs.legacyPackages.${system};

        # forge CLI, built from the forge source input.
        forgeCli = pkgs.buildGoModule {
          pname = "forge";
          version = "unstable";
          src = forge;
          subPackages = [ "cmd/forge" ];
          vendorHash = "sha256-HqO2GsPkpACAlNSm6VGoyAWKzWgkADmDrevLHIHNTaI=";
          go = pkgs.go_1_26;
        };
      in
      {
        packages.forge = forgeCli;

        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            go_1_26 # Go toolchain (matches go.mod / forge requirement)
            gopls # Go language server
            gotools # goimports etc.
            golangci-lint # Go meta-linter (see .golangci.yaml)
            git
            forgeCli # forge CLI (issue-tracker access / auth setup)
            pre-commit # git pre-commit hooks (see .pre-commit-config.yaml)
            shellcheck
            markdownlint-cli
            ripgrep
            go-task # Task runner: run `task` to build everything
            nodejs # acpx runtime (acpx is a Node CLI)
            pnpm # installs acpx into node_modules/ from pnpm-lock.yaml
          ];
        };
      }
    );
}
