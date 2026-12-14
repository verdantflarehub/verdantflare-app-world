import test from 'node:test'
import assert from 'node:assert/strict'
import { personSections } from '../src/platform/person-sections.ts'
const id=(n:number)=>'019abcde-0000-7000-8000-'+String(n).padStart(12,'0')
const card=(n:number,asset_type:string)=>({asset_id:id(n),head_asset_version_id:id(100+n),name:'样本'+n,asset_type,subjects:['hub'],created_at:'2026-12-13'})
test('人物依明确主体归组，保留各形象的固定版本和无归属档案',()=>{
 const designs = [ ['晴子'], ['小月'], ['晴子'], [], ['晴子','小月'] ].map((subjects,i)=>({...card(i+1,'character-image'),subjects}))
 const result = personSections(designs)
 assert.deepEqual(result.map(g=>g.label),['晴子','小月','',''])
 assert.deepEqual(result[0].cards,[designs[0],designs[2]])
 assert.equal(result.flatMap(g=>g.cards).length,designs.length)
})
