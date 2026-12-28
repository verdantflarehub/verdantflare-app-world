"""Integrate only fresh director samples. No timer can move a disconnected camera."""
import math
from stage_rc import quat_to_rotator, camera_calls


class Walk:
    def __init__(self, collision=None):
        self.last = None
        self.seat = self.seq = -1
        self.walls = []
        if collision:
            r = float(collision["half_width"])
            for _, lo, hi in collision["static"] + collision["doors_ready"]:
                if hi[1] > .1 and lo[1] < collision["height"]:
                    self.walls.append((lo[0]-r, hi[0]+r, lo[2]-r, hi[2]+r))

    def free(self, x, z):
        return not any(a < x < b and c < z < d for a,b,c,d in self.walls)

    def sample(self, doc, seat, pose, now):
        seq = doc.get("seq")
        if doc.get("seat_generation") != seat or type(seq) is not int or seq <= 0 or (seat == self.seat and seq <= self.seq):
            raise ValueError("STALE_WALK")
        keys = doc["keys"]
        if not isinstance(keys, list) or len(keys)>5 or any(k not in ("w","a","s","d","shift") for k in keys):
            raise ValueError("INVALID_KEYS")
        dx, dy = float(doc["dx"]), float(doc["dy"])
        if not math.isfinite(dx+dy) or max(abs(dx),abs(dy))>360:
            raise ValueError("INVALID_ANGLE")
        dt = now-self.last if self.last is not None and seat == self.seat else 0
        self.seq, self.seat, self.last = seq, seat, now if keys else None
        if dt >= .2:
            dt = 0
        rot = quat_to_rotator(pose["rotation_quat_xyzw"])
        yaw = math.radians(rot["Yaw"] + dx)
        pitch = math.radians(max(-85,min(85,rot["Pitch"]-dy)))
        f = ("w" in keys)-("s" in keys)
        side = ("d" in keys)-("a" in keys)
        dist = dt*(3 if "shift" in keys else 1)/max(1,math.hypot(f,side))
        x,z = pose["location_cm"][1]/100,-pose["location_cm"][0]/100
        n = max(1,math.ceil(dist/.04))
        for _ in range(n):
            nx = x+(f*math.sin(yaw)+side*math.cos(yaw))*dist/n
            nz = z-(f*math.cos(yaw)-side*math.sin(yaw))*dist/n
            if self.free(nx,z):
                x = nx
            if self.free(x,nz):
                z = nz
        sy,cy = math.sin(yaw/2),math.cos(yaw/2)
        sp,cp = math.sin(pitch/2),math.cos(pitch/2)
        return dict(pose, location_cm=[-z*100,x*100,165.], rotation_quat_xyzw=[sy*sp,-cy*sp,sy*cp,cy*cp])


def move(rc, camera_id, pose):
    camera = dict(LocationCm=pose["location_cm"], RotationQuatXYZW=pose["rotation_quat_xyzw"],
                  SensorWidthMm=pose["sensor_width_mm"], FocalLengthMm=pose["focal_length_mm"],
                  SensorHeightMm=pose["sensor_height_mm"])
    rc.run(camera_calls(rc.actor(camera_id), camera, "")[:1])
