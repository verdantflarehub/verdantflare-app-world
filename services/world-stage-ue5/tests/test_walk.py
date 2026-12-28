import pytest
from walk import Walk


def test_walk():
    w = Walk()
    pose = dict(location_cm=[0,0,165], rotation_quat_xyzw=[0,0,0,1])
    msg = dict(keys=["w"], dx=0, dy=0, seat_generation=1, seq=1)
    w.sample(msg,1,pose,0)
    with pytest.raises(ValueError):
        w.sample(msg,1,pose,.01)
    with pytest.raises(ValueError):
        w.sample(msg,2,pose,.01)
    p = w.sample(dict(msg,seq=2),1,pose,.1)
    assert p["location_cm"][0] == pytest.approx(10)
    assert w.sample(dict(msg,seq=3),1,p,.31) == p
    assert w.sample(dict(msg,seq=4,keys=[]),1,p,.32) == p
    w.walls = [(-1,1,-1,-.11)]
    w.sample(dict(msg,seq=5),1,p,.35)
    assert w.sample(dict(msg,seq=6),1,p,.45) == p
