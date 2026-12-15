#!/usr/bin/env python3
"""Reads the build manifest of ChainSafe/lodestar (build.zig.zon) for the
adapter's build:

    modules.py <lodestar checkout> <hashtree-z checkout> <generated dir> <module>...

writes <generated dir>/build_options.zig, the options module the library's
build generates (every option at its default, an option without one
null), and prints the arguments of `zig build-exe` that define the named
modules and what they import, one per line: `--dep` lines and a
`-M<name>=<root source>` line per module. hashtree is the manifest's one
dependency among them: its module is the binding's root file in the
hashtree-z checkout, with the header its build installs, or, for a binding
that imports the C declarations as the module hashtree_c, with
<generated dir>/hashtree_c.zig.

    modules.py --dependency <lodestar checkout> <name>

prints the repository and the commit the manifest pins the dependency
<name> at.

    modules.py --zig-version <lodestar checkout>

prints the Zig release the manifest asks for (minimum_zig_version).
"""
import os
import re
import sys


def block(text, opener):
    """The text between the braces of the first `<opener> = .{`."""
    start = text.index(opener + ' = .{') + len(opener + ' = .{')
    depth, i, in_string = 1, start, False
    while depth:
        c = text[i]
        if in_string:
            if c == '\\':
                i += 1
            elif c == '"':
                in_string = False
        elif c == '"':
            in_string = True
        elif c == '/' and text[i + 1] == '/':
            i = text.index('\n', i)
        elif c == '{':
            depth += 1
        elif c == '}':
            depth -= 1
        i += 1
    return text[start:i - 1]


def entries(body):
    """The `.name = .{ ... }` entries of a block, name to text."""
    out, i = {}, 0
    for m in re.finditer(r'\.(\w+) = \.\{', body):
        if m.start() < i:
            continue
        inner = block(body[m.start():], '.' + m.group(1))
        out[m.group(1)] = inner
        i = m.end() + len(inner)
    return out


ZIG_TYPES = {'string': '[]const u8'}


def options(manifest):
    lines = ['// The options of the library build, at their defaults.']
    for name, body in entries(block(block(manifest, '.options_modules'), '.build_options')).items():
        typ = re.search(r'\.type = \.(\w+)', body).group(1)
        typ = ZIG_TYPES.get(typ, typ)
        default = re.search(r'\.default = ([^,\n]+),', body)
        if default:
            lines.append(f'pub const {name}: {typ} = {default.group(1)};')
        else:
            lines.append(f'pub const {name}: ?{typ} = null;')
    return '\n'.join(lines) + '\n'


def main(argv):
    if argv[1] == '--zig-version':
        manifest = open(os.path.join(argv[2], 'build.zig.zon')).read()
        print(re.search(r'\.minimum_zig_version = "([^"]+)"', manifest).group(1))
        return
    if argv[1] == '--dependency':
        manifest = open(os.path.join(argv[2], 'build.zig.zon')).read()
        url = re.search(r'\.url = "([^"]+)"', entries(block(manifest, '.dependencies'))[argv[3]]).group(1)
        repo, rev = url.rsplit('#', 1)
        print(repo.removeprefix('git+'), rev)
        return
    lodestar, hashtree, generated = argv[1:4]
    manifest = open(os.path.join(lodestar, 'build.zig.zon')).read()
    with open(os.path.join(generated, 'build_options.zig'), 'w') as f:
        f.write(options(manifest))
    modules = entries(block(manifest, '.modules'))
    done, todo = [], list(argv[4:])
    while todo:
        name = todo.pop(0)
        if name in done:
            continue
        done.append(name)
        if name == 'build_options':
            print(f'-Mbuild_options={generated}/build_options.zig')
            continue
        if name == 'hashtree':
            root = f'{hashtree}/src/root.zig'
            if '@import("hashtree_c")' in open(root).read():
                # The binding reads the C declarations from a module of
                # their own, which build.sh translates from the header.
                print(f'--dep\nhashtree_c\n-Mhashtree={root}\n-Mhashtree_c={generated}/hashtree_c.zig')
            else:
                print(f'-I\n{hashtree}/zig-out/include\n-Mhashtree={root}')
            continue
        body = modules[name]
        imports = re.search(r'\.imports = \.\{([^}]*)\}', body)
        deps = re.findall(r'\.(\w+)', imports.group(1)) if imports else []
        for dep in deps:
            print(f'--dep\n{dep}')
        root = re.search(r'\.root_source_file = "([^"]+)"', body).group(1)
        print(f'-M{name}={lodestar}/{root}')
        todo.extend(deps)


if __name__ == '__main__':
    main(sys.argv)
