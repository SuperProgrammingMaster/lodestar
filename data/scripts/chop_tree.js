// description: Find a nearby tree trunk, chop up to 6 logs vertically, and collect drops. Args: {radius: 24, block: "log", max_logs: 6}
var radius = (args && args.radius) || 24;
var block = (args && args.block) || "log";
var maxLogs = (args && args.max_logs) || 6;

var hits = bot.find({block: block, radius: radius, limit: 12});
if (!hits || !hits.length) {
  throw new Error("no " + block + " found within " + radius + " blocks");
}

// Pick the nearest reachable trunk base.
var target = hits[0];
bot.goto({x: target.pos[0], y: target.pos[1], z: target.pos[2], range: 2.5, dig: true});

var broken = 0;
for (var dy = 0; dy < maxLogs; dy++) {
  var bx = target.pos[0], by = target.pos[1] + dy, bz = target.pos[2];
  var blk = bot.block({x: bx, y: by, z: bz});
  if (!blk || !blk.name || blk.name.indexOf("log") < 0) {
    if (dy > 0) break;
  }
  var res = bot.try("break", {x: bx, y: by, z: bz});
  if (!res.ok) break;
  broken++;
}

bot.try("collect", {radius: 8, item: block});
return {broken: broken, origin: target.pos};
