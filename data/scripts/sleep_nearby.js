// description: Find a nearby bed within radius, walk to it, and use it to sleep or set spawn. Args: {radius: 24}
var radius = (args && args.radius) || 24;
var beds = bot.find({block: "bed", radius: radius, limit: 6});
if (!beds || !beds.length) {
  throw new Error("no bed found within " + radius + " blocks");
}
var bed = beds[0];
bot.goto({x: bed.pos[0], y: bed.pos[1], z: bed.pos[2], range: 2.5});
var res = bot.use_block({x: bed.pos[0], y: bed.pos[1], z: bed.pos[2]});
return {bed: bed.pos, used: res};
