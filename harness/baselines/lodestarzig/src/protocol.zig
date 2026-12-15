//! The adapter side of benchwrap's protocol (harness/benchwrap): the
//! pattern and the iteration counts the wrapper passes, the messages on
//! file descriptor 3, the counting allocator, and the measuring loop with
//! the kit's policy.

const std = @import("std");
const linux = std.os.linux;

/// A batch of iterations may keep this much of results before they are
/// released between batches, as the kit's collections are spaced.
pub const drop_batch: usize = 256 << 20;

extern "c" fn regcomp(preg: *anyopaque, pattern: [*:0]const u8, cflags: c_int) c_int;
extern "c" fn regexec(preg: *const anyopaque, string: [*:0]const u8, nmatch: usize, pmatch: ?*anyopaque, eflags: c_int) c_int;
extern "c" fn write(fd: c_int, buf: [*]const u8, n: usize) isize;
extern "c" fn fcntl(fd: c_int, cmd: c_int, ...) c_int;
extern "c" fn close(fd: c_int) c_int;
extern "c" fn usleep(usec: c_uint) c_int;

// glibc's values of the POSIX regular expression flags.
const REG_EXTENDED: c_int = 1;
const REG_NOSUB: c_int = 8;
const F_GETFD: c_int = 1;

/// Storage of a glibc regex_t (64 bytes on x86-64; its bit fields keep
/// the C declaration from translating).
const Regex = extern struct { bytes: [128]u8 align(16) };

pub const Leaf = struct {
    engine: []const u8,
    object: []const u8,
    op: []const u8,
};

/// Counts the allocations and the bytes going through it, and the bytes
/// alive, over the allocator it wraps.
pub const Counting = struct {
    child: std.mem.Allocator,
    allocs: u64 = 0,
    bytes: u64 = 0,
    live: usize = 0,

    pub fn allocator(self: *Counting) std.mem.Allocator {
        return .{ .ptr = self, .vtable = &vtable };
    }

    const vtable: std.mem.Allocator.VTable = .{ .alloc = alloc, .resize = resize, .remap = remap, .free = free };

    fn alloc(ctx: *anyopaque, len: usize, alignment: std.mem.Alignment, ra: usize) ?[*]u8 {
        const self: *Counting = @ptrCast(@alignCast(ctx));
        const p = self.child.rawAlloc(len, alignment, ra) orelse return null;
        self.allocs += 1;
        self.bytes += len;
        self.live += len;
        return p;
    }

    fn resized(self: *Counting, old: usize, new: usize) void {
        if (new > old) {
            self.allocs += 1;
            self.bytes += new - old;
        }
        self.live = self.live - old + new;
    }

    fn resize(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, new_len: usize, ra: usize) bool {
        const self: *Counting = @ptrCast(@alignCast(ctx));
        if (!self.child.rawResize(memory, alignment, new_len, ra)) return false;
        self.resized(memory.len, new_len);
        return true;
    }

    fn remap(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, new_len: usize, ra: usize) ?[*]u8 {
        const self: *Counting = @ptrCast(@alignCast(ctx));
        const p = self.child.rawRemap(memory, alignment, new_len, ra) orelse return null;
        self.resized(memory.len, new_len);
        return p;
    }

    fn free(ctx: *anyopaque, memory: []u8, alignment: std.mem.Alignment, ra: usize) void {
        const self: *Counting = @ptrCast(@alignCast(ctx));
        self.live -= memory.len;
        self.child.rawFree(memory, alignment, ra);
    }
};

pub fn now() u64 {
    var ts: linux.timespec = undefined;
    _ = linux.clock_gettime(.MONOTONIC, &ts);
    return @as(u64, @intCast(ts.sec)) * 1_000_000_000 + @as(u64, @intCast(ts.nsec));
}

/// A Go duration ("2s", "500ms", "1m") in nanoseconds; 0 when not one.
fn parseDuration(text: []const u8) u64 {
    const t = std.mem.trim(u8, text, " \t");
    var i: usize = 0;
    while (i < t.len and (std.ascii.isDigit(t[i]) or t[i] == '.')) i += 1;
    if (i == 0) return 0;
    const v = std.fmt.parseFloat(f64, t[0..i]) catch return 0;
    const unit = t[i..];
    const scale: f64 = if (std.mem.eql(u8, unit, "ns"))
        1
    else if (std.mem.eql(u8, unit, "us") or std.mem.eql(u8, unit, "µs"))
        1e3
    else if (std.mem.eql(u8, unit, "ms"))
        1e6
    else if (std.mem.eql(u8, unit, "s"))
        1e9
    else if (std.mem.eql(u8, unit, "m"))
        60e9
    else
        return 0;
    return @intFromFloat(v * scale);
}

/// Go testing's rounding of the next count: 1, 2, 5, 10, 20, 50, ...
fn roundUp(n: u64) u64 {
    var base: u64 = 1;
    while (base * 10 <= n) base *= 10;
    if (n <= base) return base;
    if (n <= 2 * base) return 2 * base;
    if (n <= 5 * base) return 5 * base;
    return 10 * base;
}

const Fixed = struct { op: []const u8, n: u64 };

pub const Session = struct {
    fd: c_int,
    gpa: std.mem.Allocator,
    counting: *Counting,
    pattern: []Regex,
    iters: []Fixed,
    fixed: u64,
    target: u64, // nanoseconds, 0 when the count is fixed

    /// Takes the pipe on file descriptor 3 (stderr when run by hand) and
    /// the environment of the wrapper. gpa holds the session's own state;
    /// counting is the allocator the measured calls go through.
    pub fn open(gpa: std.mem.Allocator, counting: *Counting, env: *const std.process.Environ.Map) !Session {
        var s: Session = .{
            .fd = if (fcntl(3, F_GETFD) != -1) 3 else 2,
            .gpa = gpa,
            .counting = counting,
            .pattern = &.{},
            .iters = &.{},
            .fixed = 0,
            .target = 0,
        };
        var pattern: std.ArrayList(Regex) = .empty;
        var parts = std.mem.splitScalar(u8, env.get("BENCH_PATTERN") orelse ".", '/');
        while (parts.next()) |p| {
            const z = try gpa.dupeSentinel(u8, p, 0);
            var re: Regex = undefined;
            if (regcomp(&re, z.ptr, REG_EXTENDED | REG_NOSUB) != 0) {
                std.debug.print("bad pattern element: {s}\n", .{p});
                std.process.exit(2);
            }
            try pattern.append(gpa, re);
        }
        s.pattern = try pattern.toOwnedSlice(gpa);

        var iters: std.ArrayList(Fixed) = .empty;
        var pairs = std.mem.splitScalar(u8, env.get("BENCH_ITERS") orelse "", ',');
        while (pairs.next()) |pair| {
            const eq = std.mem.indexOfScalar(u8, pair, '=') orelse continue;
            const n = std.fmt.parseInt(u64, std.mem.trim(u8, pair[eq + 1 ..], " "), 10) catch continue;
            try iters.append(gpa, .{ .op = try gpa.dupe(u8, std.mem.trim(u8, pair[0..eq], " ")), .n = n });
        }
        s.iters = try iters.toOwnedSlice(gpa);

        const bench_time = env.get("BENCH_TIME") orelse "1x";
        if (std.mem.endsWith(u8, bench_time, "x")) {
            s.fixed = @max(1, std.fmt.parseInt(u64, bench_time[0 .. bench_time.len - 1], 10) catch 1);
        } else {
            s.target = parseDuration(bench_time);
            if (s.target == 0) s.fixed = 1;
        }
        return s;
    }

    /// Go testing's matching: each element of the pattern against the
    /// element of "BenchmarkReal/<Engine>/<Object>/<Op>" at its position.
    pub fn matches(s: *const Session, l: Leaf) bool {
        const name = [_][]const u8{ "BenchmarkReal", l.engine, l.object, l.op };
        var buf: [256]u8 = undefined;
        for (s.pattern, 0..) |*re, i| {
            if (i >= name.len) break;
            const n = name[i].len;
            if (n >= buf.len) return false;
            @memcpy(buf[0..n], name[i]);
            buf[n] = 0;
            const z = buf[0..n :0];
            if (regexec(re, z.ptr, 0, null, 0) != 0) return false;
        }
        return true;
    }

    fn send(s: *const Session, comptime fmt: []const u8, args: anytype) void {
        var buf: [512]u8 = undefined;
        const line = std.fmt.bufPrint(&buf, fmt ++ "\n", args) catch return;
        var off: usize = 0;
        while (off < line.len) {
            const n = write(s.fd, line.ptr + off, line.len - off);
            if (n <= 0) return;
            off += @intCast(n);
        }
    }

    /// Names the measuring thread.
    pub fn thread(s: *const Session) void {
        s.send("thread {d}", .{linux.gettid()});
    }

    /// Closes the pipe once every leaf is sent, then keeps the measuring
    /// thread alive a moment: the wrapper reads the thread's figures from
    /// /proc when it handles the last line.
    pub fn finish(s: *const Session) void {
        if (s.fd == 3) _ = close(s.fd);
        _ = usleep(100_000);
    }

    pub fn fail(s: *const Session, l: Leaf, msg: []const u8) void {
        s.send("fail {s}/{s}/{s} {s}", .{ l.engine, l.object, l.op, msg });
    }

    pub fn skip(s: *const Session, l: Leaf) void {
        s.send("skip {s}/{s}/{s}", .{ l.engine, l.object, l.op });
    }

    /// What the context holds outside the counting allocator (the nodes
    /// of its trees, which come from a pool).
    fn extra(ctx: anytype) usize {
        return if (@hasDecl(@TypeOf(ctx.*), "extraLive")) ctx.extraLive() else 0;
    }

    /// What one iteration keeps alive: the heap behind the counting
    /// allocator plus what the context holds elsewhere.
    fn live(s: *const Session, ctx: anytype) usize {
        return s.counting.live + extra(ctx);
    }

    const Timed = struct { elapsed: u64, bytes: u64, allocs: u64 };

    /// n iterations. The context keeps the results of an iteration; they
    /// are released between batches inside pause / resume, outside the
    /// timed and counted windows. The bytes of a window are those of the
    /// allocator plus what the context took outside it. The first iteration tells how much one
    /// keeps alive, which sizes the batch under drop_batch and the room
    /// the context reserves for its results, so that no bookkeeping
    /// allocation lands in a timed window. The last iteration's results
    /// stay for the caller's check.
    fn timed(s: *const Session, l: Leaf, n: u64, ctx: anytype) !Timed {
        var t: Timed = .{ .elapsed = 0, .bytes = 0, .allocs = 0 };
        var every: u64 = 1;
        ctx.drop();
        try ctx.reserve(1);
        const live0 = s.live(ctx);
        s.send("begin {s}/{s}/{s}", .{ l.engine, l.object, l.op });
        var a0 = s.counting.allocs;
        var b0 = s.counting.bytes;
        var x0 = extra(ctx);
        var start = now();
        var i: u64 = 0;
        while (i < n) : (i += 1) {
            try ctx.iter();
            const last = i + 1 == n;
            if (!last and i != 0 and (i + 1) % every != 0) continue;
            t.elapsed += now() - start;
            t.allocs += s.counting.allocs - a0;
            t.bytes += s.counting.bytes - b0 + (extra(ctx) -| x0);
            s.send("pause", .{});
            if (last) break;
            if (i == 0) {
                const now_live = s.live(ctx);
                const kept = if (now_live > live0) now_live - live0 else 0;
                every = if (kept == 0) std.math.maxInt(u64) else @max(1, drop_batch / kept);
                ctx.drop();
                try ctx.reserve(@intCast(@min(every, n)));
            } else {
                ctx.drop();
            }
            s.send("resume", .{});
            a0 = s.counting.allocs;
            b0 = s.counting.bytes;
            x0 = extra(ctx);
            start = now();
        }
        return t;
    }

    /// The timed loop of an operation on a fresh input per iteration: the
    /// context's prepare runs before every iteration and the results of
    /// the one before are released, all with the counters paused; the
    /// clock runs around iter alone.
    fn timedPrepared(s: *const Session, l: Leaf, n: u64, ctx: anytype) !Timed {
        var t: Timed = .{ .elapsed = 0, .bytes = 0, .allocs = 0 };
        ctx.drop();
        try ctx.reserve(1);
        try ctx.prepare();
        s.send("begin {s}/{s}/{s}", .{ l.engine, l.object, l.op });
        var i: u64 = 0;
        while (i < n) : (i += 1) {
            const a0 = s.counting.allocs;
            const b0 = s.counting.bytes;
            const x0 = extra(ctx);
            const start = now();
            try ctx.iter();
            t.elapsed += now() - start;
            t.allocs += s.counting.allocs - a0;
            t.bytes += s.counting.bytes - b0 + (extra(ctx) -| x0);
            s.send("pause", .{});
            if (i + 1 == n) break;
            ctx.drop();
            try ctx.prepare();
            s.send("resume", .{});
        }
        return t;
    }

    /// Measures one leaf through its context:
    ///
    ///   iter()      one iteration, keeping its results
    ///   reserve(n)  room for the results of n iterations
    ///   drop()      releases the results kept
    ///   check()     null when the last iteration's results are right,
    ///               else the message
    ///   prepare()   optional: a fresh input for the next iteration
    ///   extraLive() optional: bytes kept alive outside the allocator
    ///
    /// The untimed warm-up calls (two when the operation allocates), then
    /// the fixed iterations, or a count grown as Go's testing does until
    /// a batch reaches the benchtime; then the check of the output, as
    /// the kit checks a leaf after its loop, and the result line.
    pub fn run(s: *const Session, l: Leaf, ctx: anytype) void {
        s.measure(l, ctx) catch |err| s.fail(l, @errorName(err));
        ctx.drop();
    }

    fn measure(s: *const Session, l: Leaf, ctx: anytype) !void {
        const prepared = @hasDecl(@TypeOf(ctx.*), "prepare");
        var fixed: u64 = 0;
        for (s.iters) |f| {
            if (std.mem.eql(u8, f.op, l.op)) fixed = f.n;
        }
        var n: u64 = if (fixed > 0) fixed else @max(1, s.fixed);

        var warmups: u64 = 1;
        try ctx.reserve(1);
        if (prepared) try ctx.prepare();
        const a0 = s.counting.allocs;
        const live0 = s.live(ctx);
        try ctx.iter();
        const allocates = s.counting.allocs != a0 or s.live(ctx) != live0;
        ctx.drop();
        if (allocates) {
            if (prepared) try ctx.prepare();
            try ctx.iter();
            ctx.drop();
            warmups = 2;
        }

        while (true) {
            const t = if (prepared) try s.timedPrepared(l, n, ctx) else try s.timed(l, n, ctx);
            if (s.target > 0 and fixed == 0 and t.elapsed < s.target) {
                // Go's testing: the count the benchtime predicts, a fifth
                // more, at most a hundredfold and at least one more, at
                // most 1e9, rounded up to 1, 2, 5 times a power of ten.
                const predicted = @as(f64, @floatFromInt(n)) * @as(f64, @floatFromInt(s.target)) / @as(f64, @floatFromInt(@max(t.elapsed, 1))) * 1.2;
                var next: u64 = if (predicted > 1e9) 1_000_000_000 else @intFromFloat(predicted);
                next = @min(next, 100 * n);
                next = @max(next, n + 1);
                n = roundUp(@min(next, 1_000_000_000));
                continue;
            }
            if (ctx.check()) |msg| {
                s.fail(l, msg);
            } else {
                s.send("end {s}/{s}/{s} iters={d} ns={d} bytes={d} allocs={d} warmup={d}", .{ l.engine, l.object, l.op, n, t.elapsed, t.bytes, t.allocs, warmups });
            }
            return;
        }
    }
};
