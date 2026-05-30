{
  description = "AgentLoop environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = nixpkgs.legacyPackages.${system};
      in
      {
        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            go_1_26 # Go toolchain (matches go.mod / forge requirement)
            gopls # Go language server
            gotools # goimports etc.
            git
            pre-commit # git pre-commit hooks (see .pre-commit-config.yaml)
            shellcheck
            markdownlint-cli
            ripgrep
            go-task # Task runner: run `task` to build everything
          ];

        };
      }
    );
}
