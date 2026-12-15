//! The adapter of Lodestar's Zig ssz module (ChainSafe/lodestar, src/ssz)
//! for benchwrap: the harness objects in the generated types
//! (gen_fulu.zig, gen_gloas.zig, both presets in one module), every
//! operation measured with the kit's policy, the figures sent over the
//! protocol (harness/benchwrap).
//!
//! Two engines, the library's two representations of an object:
//!
//!   LodestarZigValue  the value: a struct of the type's fields.
//!                     Unmarshal (bytes.toValue into a fresh value),
//!                     SizeSSZ (value.serializedSize), Marshal (a new
//!                     buffer, value.toBytes), MarshalTo (the same
//!                     into a buffer kept across iterations),
//!                     HashTreeRoot (value.hashTreeRoot) and
//!                     GetTree (tree.fromValue into a node pool, with the
//!                     root of that tree).
//!   LodestarZigTree   the tree: nodes of a persistent merkle tree in a
//!                     pool. Unmarshal (tree.fromBytes), SizeSSZ, Marshal
//!                     and MarshalTo (tree.serializedSize and
//!                     tree.toBytes) and HashTreeRoot
//!                     (getRoot). A node caches its root, so HashTreeRoot
//!                     hashes a fresh tree per iteration, decoded with the
//!                     counters paused.
//!
//! The tree can hash on several threads (getRootParallel, the chunked
//! leaves of the per-validator lists): that is the engine
//! LodestarZigTreeAsync, HashTreeRoot alone, on an Io of as many threads
//! as BENCH_PARALLEL_CPUS names cpus, the measuring thread allowed on
//! those cpus for the time of the leaf. It is offered when the variable
//! names more than one cpu and the library has the call.
//!
//! The names are those of the library's layout that groups the operations
//! by representation; a version that declares the value's operations on
//! the type itself (deserializeFromBytes, serializeIntoBytes) is measured
//! through those.
//!
//! The library has no stream reader or writer.
//!
//! Objects of a fork: the state, the block, the block set, and (Gloas)
//! the envelope, plus the minimal-preset state and block.
//!
//! Memory: values and buffers are allocated through a counting allocator
//! over libc's malloc, which gives the bytes and allocations of an
//! operation; what an operation frees inside itself is part of it, the
//! results of a batch are released between batches with the counters
//! paused. The nodes of a tree come from a pool of fixed capacity,
//! created before the loop.

const std = @import("std");
const ssz = @import("ssz");
const pmt = @import("persistent_merkle_tree");
const protocol = @import("protocol.zig");
const gen_fulu = @import("gen_fulu.zig");
const gen_gloas = @import("gen_gloas.zig");

const Allocator = std.mem.Allocator;
const Node = pmt.Node;
const Session = protocol.Session;
const Leaf = protocol.Leaf;

const linux = std.os.linux;

const value_engine = "LodestarZigValue";
const tree_engine = "LodestarZigTree";
const parallel_engine = "LodestarZigTreeAsync";
const has_parallel = @hasDecl(Node.Id, "getRootParallel");
const value_ops = [_][]const u8{ "Unmarshal", "SizeSSZ", "Marshal", "MarshalTo", "HashTreeRoot", "GetTree" };
const tree_ops = [_][]const u8{ "Unmarshal", "SizeSSZ", "Marshal", "MarshalTo", "HashTreeRoot" };
const parallel_ops = [_][]const u8{"HashTreeRoot"};

extern "c" fn mallopt(param: c_int, value: c_int) c_int;
const M_TRIM_THRESHOLD: c_int = -1;
const M_MMAP_MAX: c_int = -4;

/// The bytes a node takes in the pool (payload, root and state columns).
const node_bytes: usize = 44;

/// A payload: the bytes of one object with its root.
const Item = struct {
    data: []const u8,
    root: [32]u8,
};

/// The parallel hashing: an Io whose pool and the calling thread make
/// as many threads as there are cpus to hash on.
const Parallel = struct {
    io: std.Io,
    cpus: []const usize,
};

const Env = struct {
    io: std.Io,
    gpa: Allocator,
    counting: *protocol.Counting,
    a: Allocator,
    s: *const Session,
    parallel: ?Parallel,
};

/// The cpus of BENCH_PARALLEL_CPUS, a list like "2,3" or "2-4".
fn parallelCpus(gpa: Allocator, text: []const u8) ![]usize {
    var cpus: std.ArrayList(usize) = .empty;
    var parts = std.mem.splitScalar(u8, text, ',');
    while (parts.next()) |part| {
        const p = std.mem.trim(u8, part, " ");
        if (p.len == 0) continue;
        const dash = std.mem.indexOfScalar(u8, p, '-');
        const first = std.fmt.parseInt(usize, p[0 .. dash orelse p.len], 10) catch continue;
        const last = if (dash) |d| std.fmt.parseInt(usize, p[d + 1 ..], 10) catch continue else first;
        var cpu = first;
        while (cpu <= last) : (cpu += 1) try cpus.append(gpa, cpu);
    }
    return cpus.toOwnedSlice(gpa);
}

/// The calling thread allowed on the given cpus until restore; the
/// threads started meanwhile inherit that.
const Affinity = struct {
    old: linux.cpu_set_t,

    fn set(cpus: []const usize) Affinity {
        var a: Affinity = .{ .old = @splat(0) };
        _ = linux.sched_getaffinity(0, @sizeOf(linux.cpu_set_t), &a.old);
        var new: linux.cpu_set_t = @splat(0);
        for (cpus) |cpu| new[cpu / @bitSizeOf(usize)] |= @as(usize, 1) << @intCast(cpu % @bitSizeOf(usize));
        linux.sched_setaffinity(0, &new) catch {};
        return a;
    }

    fn restore(a: *const Affinity) void {
        linux.sched_setaffinity(0, &a.old) catch {};
    }
};

fn readRoot(env: Env, path: []const u8) ![32]u8 {
    const text = try std.Io.Dir.cwd().readFileAlloc(env.io, path, env.gpa, .limited(1024));
    defer env.gpa.free(text);
    var hex = std.mem.trim(u8, text, " \t\r\n");
    if (std.mem.startsWith(u8, hex, "0x")) hex = hex[2..];
    var root: [32]u8 = undefined;
    _ = try std.fmt.hexToBytes(&root, hex);
    return root;
}

/// The object <dir>/<name>.ssz with its root.
fn loadOne(env: Env, dir: []const u8, name: []const u8) ![]Item {
    const path = try std.fmt.allocPrint(env.gpa, "{s}/{s}.ssz", .{ dir, name });
    const root_path = try std.fmt.allocPrint(env.gpa, "{s}/{s}.root", .{ dir, name });
    const items = try env.gpa.alloc(Item, 1);
    items[0] = .{
        .data = try std.Io.Dir.cwd().readFileAlloc(env.io, path, env.gpa, .unlimited),
        .root = try readRoot(env, root_path),
    };
    return items;
}

/// The objects <dir>/<name>/*.ssz in the order of their names, with their
/// roots.
fn loadSet(env: Env, dir: []const u8, name: []const u8) ![]Item {
    const sub = try std.fmt.allocPrint(env.gpa, "{s}/{s}", .{ dir, name });
    var d = try std.Io.Dir.cwd().openDir(env.io, sub, .{ .iterate = true });
    defer d.close(env.io);
    var names: std.ArrayList([]const u8) = .empty;
    var it = d.iterate();
    while (try it.next(env.io)) |entry| {
        if (std.mem.endsWith(u8, entry.name, ".ssz")) try names.append(env.gpa, try env.gpa.dupe(u8, entry.name));
    }
    std.mem.sort([]const u8, names.items, {}, struct {
        fn lessThan(_: void, x: []const u8, y: []const u8) bool {
            return std.mem.lessThan(u8, x, y);
        }
    }.lessThan);
    const items = try env.gpa.alloc(Item, names.items.len);
    for (names.items, 0..) |file, i| {
        const stem = file[0 .. file.len - ".ssz".len];
        const path = try std.fmt.allocPrint(env.gpa, "{s}/{s}", .{ sub, file });
        const root_path = try std.fmt.allocPrint(env.gpa, "{s}/{s}.root", .{ sub, stem });
        items[i] = .{
            .data = try std.Io.Dir.cwd().readFileAlloc(env.io, path, env.gpa, .unlimited),
            .root = try readRoot(env, root_path),
        };
    }
    return items;
}

/// The type whose root is the object's: the type itself, or the type of
/// its Message for a signed object.
fn Rooted(comptime T: type, comptime msg: bool) type {
    return if (msg) T.getFieldType("Message") else T;
}

/// The number of parameters of a function, in either shape the language
/// describes a function type with.
fn arity(comptime f: anytype) usize {
    const info = @typeInfo(@TypeOf(f)).@"fn";
    return if (@hasField(@TypeOf(info), "params")) info.params.len else info.param_types.len;
}

/// The operations on a value of T: the library groups them under T.value,
/// or declares them on T itself.
fn ValueOps(comptime T: type) type {
    return if (@hasDecl(T, "value")) T.value else T;
}

/// A value from its encoding: bytes.toValue, or deserializeFromBytes.
inline fn valueFromBytes(comptime T: type, a: Allocator, data: []const u8, out: *T.Type) !void {
    if (comptime @hasDecl(T, "bytes")) try T.bytes.toValue(a, data, out) else try T.deserializeFromBytes(a, data, out);
}

/// The encoding of a value: value.toBytes, or serializeIntoBytes.
inline fn valueToBytes(comptime T: type, v: *const T.Type, out: []u8) usize {
    return if (comptime @hasDecl(T, "value")) T.value.toBytes(v, out) else T.serializeIntoBytes(v, out);
}

/// A tree from its encoding: tree.fromBytes, or tree.deserializeFromBytes.
inline fn treeFromBytes(comptime T: type, pool: *Node.Pool, data: []const u8) !Node.Id {
    return if (comptime @hasDecl(T.tree, "fromBytes")) T.tree.fromBytes(pool, data) else T.tree.deserializeFromBytes(pool, data);
}

/// The encoding of a tree: tree.toBytes, or tree.serializeIntoBytes.
inline fn treeToBytes(comptime T: type, node: Node.Id, pool: *Node.Pool, out: []u8) !usize {
    return if (comptime @hasDecl(T.tree, "toBytes")) T.tree.toBytes(node, pool, out) else T.tree.serializeIntoBytes(node, pool, out);
}

fn rootOf(comptime T: type, comptime msg: bool, a: Allocator, v: *const T.Type, out: *[32]u8) !void {
    const M = Rooted(T, msg);
    const m: *const M.Type = if (msg) &v.Message else v;
    // The root of a variable-size type takes an allocator in the versions
    // of the library that hash through scratch memory of their own.
    const hashTreeRoot = ValueOps(M).hashTreeRoot;
    if (comptime arity(hashTreeRoot) == 2) try hashTreeRoot(m, out) else try hashTreeRoot(a, m, out);
}

/// The node whose root is the object's, under the node of the object.
fn rootNode(comptime T: type, comptime msg: bool, node: Node.Id, pool: *Node.Pool) !Node.Id {
    return if (msg) try node.getNode(pool, comptime T.getFieldGindex("Message")) else node;
}

fn sum(items: []const Item) usize {
    var total: usize = 0;
    for (items) |it| total += it.data.len;
    return total;
}

fn largest(items: []const Item) usize {
    var most: usize = 0;
    for (items) |it| most = @max(most, it.data.len);
    return most;
}

/// A pool for the trees of an object: room for three of an iteration's
/// trees (the decoded ones, a warm-up, a fresh input) and for a batch of
/// results under the protocol's limit.
fn newPool(env: Env, per_iteration: usize) !*Node.Pool {
    const pool = try env.gpa.create(Node.Pool);
    const size = 3 * per_iteration + protocol.drop_batch / node_bytes + 1024;
    pool.* = try Node.Pool.init(.{ .allocator = env.a, .pool_size = @intCast(size) });
    return pool;
}

/// The nodes one iteration's trees take: the items are decoded into pools
/// of growing capacity until one holds them.
fn nodesPerIteration(comptime T: type, env: Env, items: []const Item) !usize {
    var size: u32 = 1 << 16;
    while (true) : (size *= 4) {
        var pool = try Node.Pool.init(.{ .allocator = env.a, .pool_size = size });
        defer pool.deinit();
        const before = pool.getNodesInUse();
        var fits = true;
        for (items) |it| {
            _ = treeFromBytes(T, &pool, it.data) catch |err| switch (err) {
                error.PoolExhausted => {
                    fits = false;
                    break;
                },
                else => return err,
            };
        }
        if (fits) return pool.getNodesInUse() - before;
        if (size >= 1 << 30) return error.PoolExhausted;
    }
}

fn poolLive(pool: *const Node.Pool) usize {
    return pool.getNodesInUse() * node_bytes + pool.chunkedLeafBytesInUse();
}

/// The operations of the value representation of T on the items; one
/// iteration of a set runs the operation on every item.
fn Value(comptime T: type, comptime msg: bool) type {
    return struct {
        const V = T.Type;
        const M = Rooted(T, msg);

        fn decode(a: Allocator, data: []const u8) !*V {
            const v = try a.create(V);
            v.* = T.default_value;
            errdefer {
                ValueOps(T).deinit(a, v);
                a.destroy(v);
            }
            try valueFromBytes(T, a, data, v);
            return v;
        }

        fn release(a: Allocator, v: *V) void {
            ValueOps(T).deinit(a, v);
            a.destroy(v);
        }

        fn encodes(a: Allocator, v: *const V, want: []const u8) !bool {
            const out = try a.alloc(u8, ValueOps(T).serializedSize(v));
            defer a.free(out);
            return valueToBytes(T, v, out) == want.len and std.mem.eql(u8, out, want);
        }

        /// Decodes every item and checks it as the kit does: the
        /// re-encoded bytes equal the input, the root equals the stored
        /// one. Returns the message of the first difference.
        fn verify(env: Env, items: []const Item, decoded: []*V) !?[]const u8 {
            for (items, 0..) |it, i| {
                const v = decode(env.a, it.data) catch |err| return try std.fmt.allocPrint(env.gpa, "decode: {s}", .{@errorName(err)});
                decoded[i] = v;
                if (!try encodes(env.a, v, it.data)) return "decoded value does not encode back to the input";
                var root: [32]u8 = undefined;
                try rootOf(T, msg, env.a, v, &root);
                if (!std.mem.eql(u8, &root, &it.root)) {
                    return try std.fmt.allocPrint(env.gpa, "root mismatch: got 0x{s} want 0x{s}", .{ std.fmt.bytesToHex(root, .lower), std.fmt.bytesToHex(it.root, .lower) });
                }
            }
            return null;
        }

        const Unmarshal = struct {
            env: Env,
            items: []const Item,
            kept: std.ArrayList(*V) = .empty,

            pub fn reserve(c: *@This(), n: usize) !void {
                try c.kept.ensureTotalCapacity(c.env.gpa, n * c.items.len);
            }
            pub fn iter(c: *@This()) !void {
                for (c.items) |it| c.kept.appendAssumeCapacity(try decode(c.env.a, it.data));
            }
            pub fn drop(c: *@This()) void {
                for (c.kept.items) |v| release(c.env.a, v);
                c.kept.clearRetainingCapacity();
            }
            pub fn check(c: *@This()) ?[]const u8 {
                const last = c.kept.items[c.kept.items.len - c.items.len ..];
                for (c.items, last) |it, v| {
                    if (!(encodes(c.env.a, v, it.data) catch false)) return "decoded value does not encode back to the input";
                }
                return null;
            }
        };

        const Size = struct {
            decoded: []const *V,
            want: usize,
            size: usize = 0,

            pub fn reserve(_: *@This(), _: usize) !void {}
            pub fn iter(c: *@This()) !void {
                var size: usize = 0;
                for (c.decoded) |v| size += ValueOps(T).serializedSize(v);
                c.size = size;
            }
            pub fn drop(_: *@This()) void {}
            pub fn check(c: *@This()) ?[]const u8 {
                return if (c.size == c.want) null else "size differs from the input length";
            }
        };

        const Marshal = struct {
            env: Env,
            items: []const Item,
            decoded: []const *V,
            kept: std.ArrayList([]u8) = .empty,

            pub fn reserve(c: *@This(), n: usize) !void {
                try c.kept.ensureTotalCapacity(c.env.gpa, n * c.items.len);
            }
            pub fn iter(c: *@This()) !void {
                for (c.decoded) |v| {
                    const out = try c.env.a.alloc(u8, ValueOps(T).serializedSize(v));
                    _ = valueToBytes(T, v, out);
                    c.kept.appendAssumeCapacity(out);
                }
            }
            pub fn drop(c: *@This()) void {
                for (c.kept.items) |out| c.env.a.free(out);
                c.kept.clearRetainingCapacity();
            }
            pub fn check(c: *@This()) ?[]const u8 {
                const last = c.kept.items[c.kept.items.len - c.items.len ..];
                for (c.items, last) |it, out| {
                    if (!std.mem.eql(u8, out, it.data)) return "marshal output differs from input";
                }
                return null;
            }
        };

        /// One buffer kept across iterations, every item encoded into its
        /// start; it holds the last item after an iteration.
        const MarshalTo = struct {
            items: []const Item,
            decoded: []const *V,
            buf: []u8,
            want: usize,
            size: usize = 0,

            pub fn reserve(_: *@This(), _: usize) !void {}
            pub fn iter(c: *@This()) !void {
                var size: usize = 0;
                for (c.decoded) |v| size += valueToBytes(T, v, c.buf);
                c.size = size;
            }
            pub fn drop(_: *@This()) void {}
            pub fn check(c: *@This()) ?[]const u8 {
                const last = c.items[c.items.len - 1].data;
                if (c.size != c.want or !std.mem.eql(u8, c.buf[0..last.len], last)) return "marshalTo output differs from input";
                return null;
            }
        };

        const HashTreeRoot = struct {
            env: Env,
            items: []const Item,
            decoded: []const *V,
            roots: [][32]u8,

            pub fn reserve(_: *@This(), _: usize) !void {}
            pub fn iter(c: *@This()) !void {
                for (c.decoded, c.roots) |v, *root| try rootOf(T, msg, c.env.a, v, root);
            }
            pub fn drop(_: *@This()) void {}
            pub fn check(c: *@This()) ?[]const u8 {
                for (c.items, c.roots) |it, root| {
                    if (!std.mem.eql(u8, &root, &it.root)) return "root mismatch";
                }
                return null;
            }
        };

        /// The value (the Message of a signed object) built into its
        /// tree in the pool, and the root of that tree.
        const GetTree = struct {
            env: Env,
            items: []const Item,
            decoded: []const *V,
            pool: *Node.Pool,
            roots: [][32]u8,
            kept: std.ArrayList(Node.Id) = .empty,

            pub fn reserve(c: *@This(), n: usize) !void {
                try c.kept.ensureTotalCapacity(c.env.gpa, n * c.items.len);
            }
            pub fn iter(c: *@This()) !void {
                for (c.decoded, c.roots) |v, *root| {
                    const m: *const M.Type = if (msg) &v.Message else v;
                    const node = try M.tree.fromValue(c.pool, m);
                    c.kept.appendAssumeCapacity(node);
                    root.* = node.getRoot(c.pool).*;
                }
            }
            pub fn drop(c: *@This()) void {
                for (c.kept.items) |node| c.pool.unref(node);
                c.kept.clearRetainingCapacity();
            }
            pub fn extraLive(c: *@This()) usize {
                return poolLive(c.pool);
            }
            pub fn check(c: *@This()) ?[]const u8 {
                for (c.items, c.roots) |it, root| {
                    if (!std.mem.eql(u8, &root, &it.root)) return "root mismatch";
                }
                return null;
            }
        };

        fn run(env: Env, leaves: []const Leaf, items: []const Item) !void {
            const s = env.s;
            const decoded = try env.gpa.alloc(*V, items.len);
            if (try verify(env, items, decoded)) |message| {
                for (leaves) |l| s.fail(l, message);
                return;
            }
            defer for (decoded) |v| release(env.a, v);
            const roots = try env.gpa.alloc([32]u8, items.len);
            for (leaves) |l| {
                if (std.mem.eql(u8, l.op, "Unmarshal")) {
                    var c: Unmarshal = .{ .env = env, .items = items };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "SizeSSZ")) {
                    var c: Size = .{ .decoded = decoded, .want = sum(items) };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "Marshal")) {
                    var c: Marshal = .{ .env = env, .items = items, .decoded = decoded };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "MarshalTo")) {
                    const buf = try env.a.alloc(u8, largest(items));
                    defer env.a.free(buf);
                    var c: MarshalTo = .{ .items = items, .decoded = decoded, .buf = buf, .want = sum(items) };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "HashTreeRoot")) {
                    var c: HashTreeRoot = .{ .env = env, .items = items, .decoded = decoded, .roots = roots };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "GetTree")) {
                    const pool = try newPool(env, try nodesPerIteration(T, env, items));
                    defer pool.deinit();
                    var c: GetTree = .{ .env = env, .items = items, .decoded = decoded, .pool = pool, .roots = roots };
                    s.run(l, &c);
                } else {
                    s.skip(l);
                }
            }
        }
    };
}

/// The operations of the tree representation of T on the items.
fn Tree(comptime T: type, comptime msg: bool) type {
    return struct {
        fn encodes(a: Allocator, pool: *Node.Pool, node: Node.Id, want: []const u8) !bool {
            const out = try a.alloc(u8, try T.tree.serializedSize(node, pool));
            defer a.free(out);
            return try treeToBytes(T, node, pool, out) == want.len and std.mem.eql(u8, out, want);
        }

        /// Decodes every item into the pool and checks it: the tree
        /// encodes back to the input, its root equals the stored one.
        fn verify(env: Env, pool: *Node.Pool, items: []const Item, decoded: []Node.Id) !?[]const u8 {
            for (items, 0..) |it, i| {
                const node = treeFromBytes(T, pool, it.data) catch |err| return try std.fmt.allocPrint(env.gpa, "decode: {s}", .{@errorName(err)});
                decoded[i] = node;
                if (!try encodes(env.a, pool, node, it.data)) return "decoded tree does not encode back to the input";
                const root = (try rootNode(T, msg, node, pool)).getRoot(pool);
                if (!std.mem.eql(u8, root, &it.root)) {
                    return try std.fmt.allocPrint(env.gpa, "root mismatch: got 0x{s} want 0x{s}", .{ std.fmt.bytesToHex(root.*, .lower), std.fmt.bytesToHex(it.root, .lower) });
                }
            }
            return null;
        }

        const Unmarshal = struct {
            env: Env,
            items: []const Item,
            pool: *Node.Pool,
            kept: std.ArrayList(Node.Id) = .empty,

            pub fn reserve(c: *@This(), n: usize) !void {
                try c.kept.ensureTotalCapacity(c.env.gpa, n * c.items.len);
            }
            pub fn iter(c: *@This()) !void {
                for (c.items) |it| c.kept.appendAssumeCapacity(try treeFromBytes(T, c.pool, it.data));
            }
            pub fn drop(c: *@This()) void {
                for (c.kept.items) |node| c.pool.unref(node);
                c.kept.clearRetainingCapacity();
            }
            pub fn extraLive(c: *@This()) usize {
                return poolLive(c.pool);
            }
            pub fn check(c: *@This()) ?[]const u8 {
                const last = c.kept.items[c.kept.items.len - c.items.len ..];
                for (c.items, last) |it, node| {
                    if (!(encodes(c.env.a, c.pool, node, it.data) catch false)) return "decoded tree does not encode back to the input";
                }
                return null;
            }
        };

        const Size = struct {
            pool: *Node.Pool,
            decoded: []const Node.Id,
            want: usize,
            size: usize = 0,

            pub fn reserve(_: *@This(), _: usize) !void {}
            pub fn iter(c: *@This()) !void {
                var size: usize = 0;
                for (c.decoded) |node| size += try T.tree.serializedSize(node, c.pool);
                c.size = size;
            }
            pub fn drop(_: *@This()) void {}
            pub fn check(c: *@This()) ?[]const u8 {
                return if (c.size == c.want) null else "size differs from the input length";
            }
        };

        const Marshal = struct {
            env: Env,
            items: []const Item,
            pool: *Node.Pool,
            decoded: []const Node.Id,
            kept: std.ArrayList([]u8) = .empty,

            pub fn reserve(c: *@This(), n: usize) !void {
                try c.kept.ensureTotalCapacity(c.env.gpa, n * c.items.len);
            }
            pub fn iter(c: *@This()) !void {
                for (c.decoded) |node| {
                    const out = try c.env.a.alloc(u8, try T.tree.serializedSize(node, c.pool));
                    c.kept.appendAssumeCapacity(out);
                    _ = try treeToBytes(T, node, c.pool, out);
                }
            }
            pub fn drop(c: *@This()) void {
                for (c.kept.items) |out| c.env.a.free(out);
                c.kept.clearRetainingCapacity();
            }
            pub fn check(c: *@This()) ?[]const u8 {
                const last = c.kept.items[c.kept.items.len - c.items.len ..];
                for (c.items, last) |it, out| {
                    if (!std.mem.eql(u8, out, it.data)) return "marshal output differs from input";
                }
                return null;
            }
        };

        const MarshalTo = struct {
            items: []const Item,
            pool: *Node.Pool,
            decoded: []const Node.Id,
            buf: []u8,
            want: usize,
            size: usize = 0,

            pub fn reserve(_: *@This(), _: usize) !void {}
            pub fn iter(c: *@This()) !void {
                var size: usize = 0;
                for (c.decoded) |node| size += try treeToBytes(T, node, c.pool, c.buf);
                c.size = size;
            }
            pub fn drop(_: *@This()) void {}
            pub fn check(c: *@This()) ?[]const u8 {
                const last = c.items[c.items.len - 1].data;
                if (c.size != c.want or !std.mem.eql(u8, c.buf[0..last.len], last)) return "marshalTo output differs from input";
                return null;
            }
        };

        /// The roots of fresh trees: prepare decodes the items again, so
        /// that no node has its root yet, and iter hashes them, on the
        /// threads of parallel when it is set.
        const HashTreeRoot = struct {
            env: Env,
            items: []const Item,
            pool: *Node.Pool,
            fresh: []Node.Id,
            rooted: []Node.Id,
            roots: [][32]u8,
            parallel: ?std.Io = null,
            held: usize = 0,

            pub fn reserve(_: *@This(), _: usize) !void {}
            pub fn prepare(c: *@This()) !void {
                for (c.items, 0..) |it, i| {
                    c.fresh[i] = try treeFromBytes(T, c.pool, it.data);
                    c.held = i + 1;
                    c.rooted[i] = try rootNode(T, msg, c.fresh[i], c.pool);
                }
            }
            pub fn iter(c: *@This()) !void {
                if (has_parallel) {
                    if (c.parallel) |io| {
                        for (c.rooted, c.roots) |node, *root| root.* = (try node.getRootParallel(c.pool, io)).*;
                        return;
                    }
                }
                for (c.rooted, c.roots) |node, *root| root.* = node.getRoot(c.pool).*;
            }
            pub fn drop(c: *@This()) void {
                for (c.fresh[0..c.held]) |node| c.pool.unref(node);
                c.held = 0;
            }
            pub fn check(c: *@This()) ?[]const u8 {
                for (c.items, c.roots) |it, root| {
                    if (!std.mem.eql(u8, &root, &it.root)) return "root mismatch";
                }
                return null;
            }
        };

        fn run(env: Env, leaves: []const Leaf, parallel_leaves: []const Leaf, items: []const Item) !void {
            const s = env.s;
            const pool = try newPool(env, try nodesPerIteration(T, env, items));
            defer pool.deinit();
            const decoded = try env.gpa.alloc(Node.Id, items.len);
            if (try verify(env, pool, items, decoded)) |message| {
                for (leaves) |l| s.fail(l, message);
                for (parallel_leaves) |l| s.fail(l, message);
                return;
            }
            defer for (decoded) |node| pool.unref(node);
            for (parallel_leaves) |l| {
                const parallel = env.parallel.?;
                var c: HashTreeRoot = .{
                    .env = env,
                    .items = items,
                    .pool = pool,
                    .fresh = try env.gpa.alloc(Node.Id, items.len),
                    .rooted = try env.gpa.alloc(Node.Id, items.len),
                    .roots = try env.gpa.alloc([32]u8, items.len),
                    .parallel = parallel.io,
                };
                const affinity = Affinity.set(parallel.cpus);
                defer affinity.restore();
                s.run(l, &c);
            }
            for (leaves) |l| {
                if (std.mem.eql(u8, l.op, "Unmarshal")) {
                    var c: Unmarshal = .{ .env = env, .items = items, .pool = pool };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "SizeSSZ")) {
                    var c: Size = .{ .pool = pool, .decoded = decoded, .want = sum(items) };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "Marshal")) {
                    var c: Marshal = .{ .env = env, .items = items, .pool = pool, .decoded = decoded };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "MarshalTo")) {
                    const buf = try env.a.alloc(u8, largest(items));
                    defer env.a.free(buf);
                    var c: MarshalTo = .{ .items = items, .pool = pool, .decoded = decoded, .buf = buf, .want = sum(items) };
                    s.run(l, &c);
                } else if (std.mem.eql(u8, l.op, "HashTreeRoot")) {
                    var c: HashTreeRoot = .{
                        .env = env,
                        .items = items,
                        .pool = pool,
                        .fresh = try env.gpa.alloc(Node.Id, items.len),
                        .rooted = try env.gpa.alloc(Node.Id, items.len),
                        .roots = try env.gpa.alloc([32]u8, items.len),
                    };
                    s.run(l, &c);
                } else {
                    s.skip(l);
                }
            }
        }
    };
}

fn leavesOf(env: Env, engine: []const u8, object_name: []const u8, ops: []const []const u8) ![]Leaf {
    var leaves: std.ArrayList(Leaf) = .empty;
    for (ops) |op| {
        const l: Leaf = .{ .engine = engine, .object = object_name, .op = op };
        if (env.s.matches(l)) try leaves.append(env.gpa, l);
    }
    return leaves.toOwnedSlice(env.gpa);
}

/// Measures the leaves of an object the pattern selects, on the payload
/// <dir>/<file>.ssz, or on the set <dir>/<file>/*.ssz.
fn object(comptime T: type, comptime msg: bool, comptime set: bool, env: Env, name: []const u8, dir: []const u8, file: []const u8) void {
    const value_leaves = leavesOf(env, value_engine, name, &value_ops) catch return;
    const tree_leaves = leavesOf(env, tree_engine, name, &tree_ops) catch return;
    const parallel_leaves: []Leaf = if (has_parallel and env.parallel != null)
        leavesOf(env, parallel_engine, name, &parallel_ops) catch return
    else
        &.{};
    if (value_leaves.len == 0 and tree_leaves.len == 0 and parallel_leaves.len == 0) return;
    const items = (if (set) loadSet(env, dir, file) else loadOne(env, dir, file)) catch |err| {
        for (value_leaves) |l| env.s.fail(l, @errorName(err));
        for (tree_leaves) |l| env.s.fail(l, @errorName(err));
        for (parallel_leaves) |l| env.s.fail(l, @errorName(err));
        return;
    };
    if (value_leaves.len > 0) {
        Value(T, msg).run(env, value_leaves, items) catch |err| {
            for (value_leaves) |l| env.s.fail(l, @errorName(err));
        };
    }
    if (tree_leaves.len > 0 or parallel_leaves.len > 0) {
        Tree(T, msg).run(env, tree_leaves, parallel_leaves, items) catch |err| {
            for (tree_leaves) |l| env.s.fail(l, @errorName(err));
            for (parallel_leaves) |l| env.s.fail(l, @errorName(err));
        };
    }
    for (items) |it| env.gpa.free(it.data);
}

pub fn main(init: std.process.Init) !void {
    // The heap stays mapped between iterations: no buffer an iteration
    // frees goes back to the kernel to be faulted in by the next one.
    _ = mallopt(M_MMAP_MAX, 0);
    _ = mallopt(M_TRIM_THRESHOLD, -1);

    const gpa = std.heap.c_allocator;
    var counting: protocol.Counting = .{ .child = std.heap.c_allocator };

    var fork: []const u8 = "fulu";
    var args = try init.minimal.args.iterateAllocator(gpa);
    _ = args.next();
    while (args.next()) |arg| {
        if (std.mem.eql(u8, arg, "--fork")) fork = args.next() orelse fork;
    }
    const data = init.environ_map.get("REAL_DATA") orelse "/srv/benchd/res/real";

    const s = try Session.open(gpa, &counting, init.environ_map);
    s.thread();
    const cpus = try parallelCpus(gpa, init.environ_map.get("BENCH_PARALLEL_CPUS") orelse "");
    var threaded: std.Io.Threaded = .init(gpa, .{ .async_limit = .limited(cpus.len -| 1) });
    const env: Env = .{
        .io = init.io,
        .gpa = gpa,
        .counting = &counting,
        .a = counting.allocator(),
        .s = &s,
        .parallel = if (cpus.len > 1) .{ .io = threaded.io(), .cpus = cpus } else null,
    };
    const dir = try std.fmt.allocPrint(gpa, "{s}/{s}", .{ data, fork });
    const min = try std.fmt.allocPrint(gpa, "{s}/minimal", .{dir});

    if (std.mem.eql(u8, fork, "fulu")) {
        const m = gen_fulu.mainnet;
        const n = gen_fulu.minimal;
        object(m.FuluBeaconState, false, false, env, "FuluState", dir, "state");
        object(m.ElectraSignedBeaconBlock, true, false, env, "FuluBlock", dir, "block");
        object(m.ElectraSignedBeaconBlock, true, true, env, "FuluBlocks", dir, "blocks");
        object(n.FuluBeaconState, false, false, env, "FuluMinState", min, "state");
        object(n.ElectraSignedBeaconBlock, true, false, env, "FuluMinBlock", min, "block");
    } else if (std.mem.eql(u8, fork, "gloas")) {
        const m = gen_gloas.mainnet;
        const n = gen_gloas.minimal;
        object(m.GloasBeaconState, false, false, env, "GloasState", dir, "state");
        object(m.GloasSignedBeaconBlock, true, false, env, "GloasBlock", dir, "block");
        object(m.GloasSignedBeaconBlock, true, true, env, "GloasBlocks", dir, "blocks");
        object(m.GloasSignedExecutionPayloadEnvelope, true, false, env, "GloasEnvelope", dir, "envelope");
        object(n.GloasBeaconState, false, false, env, "GloasMinState", min, "state");
        object(n.GloasSignedBeaconBlock, true, false, env, "GloasMinBlock", min, "block");
    } else {
        std.debug.print("unknown fork {s}\n", .{fork});
        std.process.exit(2);
    }
    s.finish();
}
