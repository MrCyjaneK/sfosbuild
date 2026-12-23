# sfosbuild

> Build sfos apps, without the hassle

## Installation

```bash
go install github.com/mrcyjanek/sfosbuild@latest
```

## Usage

```bash
Usage:
  sfosbuild [options] <sfos-version> <arch[,arch...]|all> <yaml>
  sfosbuild build [options] <sfos-version> <arch[,arch...]|all> <yaml>
  sfosbuild shell [options] <sfos-version> <arch> <yaml> [command...]
  sfosbuild deploy [options] <user@host> <yaml>
  sfosbuild --in-place <sfos-version> <arch> <yaml>
```

The package argument is one spectacle yaml or rpm spec, not the repository directory. A file inside `rpm/` packages the directory that contains `rpm/`. Any other file packages the directory that contains it. `shell` installs that package's BuildRequires into the image, then opens a shell or runs the command there.

`deploy` builds from git `HEAD` the same way `build` does, then installs the RPMs. Pass `--in-place` to deploy or build the working tree with `rpmbuild --build-in-place`. Run `make clean` and `make distclean` in the project first so a previous architecture's build cache is not packaged.

With `--stamp`, the built release is `<spec release>.<committer YYYYMMDDHHMMSS UTC>.<rev-list count>.<sfos version>`. `SFOSBUILD_RELEASE_COMMIT` selects the commit. The default commit is `HEAD`. The sfos version is the version this build targets, so a rebuild of the same commit for a newer OS compares newer and updates the package built before. Without the flag, `Release` is unchanged.

## Hooks

If you need to do some preparations inside of the image `.sfosbuild/image/*.sh`
can be used to put hook scripts in there that run at the docker prepare stage.
If anything there changes a rebuild will happen.